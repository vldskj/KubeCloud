package kubevirt

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func uploadProxyCA(server *httptest.Server) *unstructured.Unstructured {
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "cdi-uploadproxy-signer-bundle", "namespace": "cdi"},
		"data":     map[string]any{"ca-bundle.crt": string(ca)},
	}}
}

func uploadClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Group: "upload.cdi.kubevirt.io", Version: "v1beta1", Resource: "uploadtokenrequests"}: "UploadTokenRequestList",
			{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}:                "DataVolumeList",
			{Version: "v1", Resource: "configmaps"}:                                                "ConfigMapList",
		}, objects...)
	client.PrependReactor("create", "uploadtokenrequests", func(action k8stesting.Action) (bool, runtime.Object, error) {
		request := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if pvc, _, _ := unstructured.NestedString(request.Object, "spec", "pvcName"); pvc != "image-platform-alpine" {
			return true, nil, io.ErrUnexpectedEOF
		}
		_ = unstructured.SetNestedField(request.Object, "tok-123", "status", "token")
		return true, request, nil
	})
	return client
}

func TestUploaderSendsWithToken(t *testing.T) {
	var gotAuth, gotBody, gotType string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta1/upload" || r.Method != http.MethodPost {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		gotAuth, gotType = r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
	}))
	defer server.Close()
	uploader := NewUploader("fjord-vms", uploadClient(uploadProxyCA(server)), server.URL)
	if err := uploader.Send(context.Background(), "image-platform-alpine", strings.NewReader("disk bytes"), 10); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer tok-123" || gotBody != "disk bytes" || gotType != "application/octet-stream" {
		t.Fatalf("auth %q, type %q, body %q", gotAuth, gotType, gotBody)
	}
}

func TestUploaderRefusesAnUnknownCertificate(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "another-ca"}, IsCA: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca := uploadProxyCA(server)
	ca.Object["data"] = map[string]any{"ca-bundle.crt": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
	uploader := NewUploader("fjord-vms", uploadClient(ca), server.URL)
	if err := uploader.Send(context.Background(), "image-platform-alpine", strings.NewReader("x"), 1); err == nil {
		t.Fatal("sent to a proxy whose certificate CDI did not sign")
	}
}

func TestUploaderReportsAProxyError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "no space left", http.StatusInternalServerError)
	}))
	defer server.Close()
	uploader := NewUploader("fjord-vms", uploadClient(uploadProxyCA(server)), server.URL)
	err := uploader.Send(context.Background(), "image-platform-alpine", strings.NewReader("x"), 1)
	if err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Fatalf("err %v", err)
	}
}

func TestWaitUploadReady(t *testing.T) {
	dv := func(phase string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "DataVolume",
			"metadata": map[string]any{"name": "image-platform-alpine", "namespace": "fjord-vms"},
			"status":   map[string]any{"phase": phase},
		}}
	}
	ready := NewUploader("fjord-vms", uploadClient(dv("UploadReady")), "https://proxy")
	if err := ready.WaitUploadReady(context.Background(), "image-platform-alpine"); err != nil {
		t.Fatal(err)
	}
	waiting := NewUploader("fjord-vms", uploadClient(dv("UploadScheduled")), "https://proxy")
	waiting.readyTimeout, waiting.pollInterval = 50*time.Millisecond, 10*time.Millisecond
	if err := waiting.WaitUploadReady(context.Background(), "image-platform-alpine"); err == nil {
		t.Fatal("ready while CDI still schedules the upload server")
	}
}
