package kubevirt

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

var (
	uploadTokenRequestGVR = schema.GroupVersionResource{Group: "upload.cdi.kubevirt.io", Version: "v1beta1", Resource: "uploadtokenrequests"}
	configMapGVR          = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
)

const (
	// The CA CDI signs its upload proxy's certificate with (CDI pkg/operator/resources/cert/factory.go).
	uploadProxyCANamespace = "cdi"
	uploadProxyCAConfigMap = "cdi-uploadproxy-signer-bundle"
	uploadProxyCAKey       = "ca-bundle.crt"
)

// Uploader sends an uploaded image's file into its cache DataVolume through CDI's upload proxy.
type Uploader struct {
	namespace    string
	client       dynamic.Interface
	proxyURL     string
	readyTimeout time.Duration
	pollInterval time.Duration
}

// NewUploader sends files to the upload proxy at proxyURL, for instance https://cdi-uploadproxy.cdi.svc.
func NewUploader(namespace string, client dynamic.Interface, proxyURL string) *Uploader {
	return &Uploader{namespace: namespace, client: client, proxyURL: strings.TrimRight(proxyURL, "/"),
		readyTimeout: 5 * time.Minute, pollInterval: 2 * time.Second}
}

// WaitUploadReady waits until CDI's upload server for the DataVolume takes files, at most a minute.
func (u *Uploader) WaitUploadReady(ctx context.Context, dataVolume string) error {
	ctx, cancel := context.WithTimeout(ctx, u.readyTimeout)
	defer cancel()
	for {
		dv, err := u.client.Resource(dataVolumeGVR).Namespace(u.namespace).Get(ctx, dataVolume, v1.GetOptions{})
		if err == nil && statusField(dv, "phase") == "UploadReady" {
			return nil
		}
		select {
		case <-ctx.Done():
			if err != nil {
				return fmt.Errorf("upload of %s not ready: %w", dataVolume, err)
			}
			return fmt.Errorf("upload of %s not ready: phase %q", dataVolume, statusField(dv, "phase"))
		case <-time.After(u.pollInterval):
		}
	}
}

// Send streams body (size bytes) into the DataVolume's volume. It returns when the proxy has taken it all.
func (u *Uploader) Send(ctx context.Context, dataVolume string, body io.Reader, size int64) error {
	token, err := u.token(ctx, dataVolume)
	if err != nil {
		return err
	}
	client, err := u.httpClient(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.proxyURL+"/v1beta1/upload", body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("upload to %s: %w", dataVolume, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("upload to %s: %s: %s", dataVolume, resp.Status, strings.TrimSpace(string(message)))
	}
	return nil
}

// token asks CDI for a short-lived token that lets the proxy write to the DataVolume's volume.
func (u *Uploader) token(ctx context.Context, dataVolume string) (string, error) {
	request := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "upload.cdi.kubevirt.io/v1beta1",
		"kind":       "UploadTokenRequest",
		"metadata":   map[string]any{"generateName": "upload-token-", "namespace": u.namespace},
		"spec":       map[string]any{"pvcName": dataVolume},
	}}
	created, err := u.client.Resource(uploadTokenRequestGVR).Namespace(u.namespace).Create(ctx, request, v1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("upload token for %s: %w", dataVolume, err)
	}
	token, _, _ := unstructured.NestedString(created.Object, "status", "token")
	if token == "" {
		return "", fmt.Errorf("upload token for %s: empty", dataVolume)
	}
	return token, nil
}

// httpClient trusts only the CA CDI signs the proxy with. It is read for every upload since CDI renews it.
func (u *Uploader) httpClient(ctx context.Context) (*http.Client, error) {
	cm, err := u.client.Resource(configMapGVR).Namespace(uploadProxyCANamespace).Get(ctx, uploadProxyCAConfigMap, v1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("upload proxy CA: %w", err)
	}
	bundle, _, _ := unstructured.NestedString(cm.Object, "data", uploadProxyCAKey)
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(bundle)) {
		return nil, errors.New("upload proxy CA: no certificate in " + uploadProxyCAConfigMap)
	}
	return &http.Client{Transport: &http.Transport{
		TLSClientConfig:       &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		ResponseHeaderTimeout: 10 * time.Minute, // the proxy answers once the whole file is written
	}}, nil
}

// NewDynamicUploader builds an Uploader with a client from the kubeconfig (in-cluster when empty).
func NewDynamicUploader(namespace, kubeconfigPath, proxyURL string) (*Uploader, error) {
	cfg, err := buildRESTConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return NewUploader(namespace, client, proxyURL), nil
}
