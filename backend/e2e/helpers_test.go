//go:build e2e

// Package e2e runs Fjord Cloud end to end against a real cluster: the deployed API, Kubernetes, and the VMs'
// serial consoles.
//
//	FJORD_E2E_API=http://192.168.160.64:30080/api/v1 FJORD_E2E_USER=admin FJORD_E2E_PASSWORD=... KUBECONFIG=... go test -tags e2e ./e2e/ -v -timeout 30m
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

const vmNamespace = "fjord-vms"

type env struct {
	api string
	// session is the cookie of whoever the requests come from.
	session *http.Cookie
	kube    dynamic.Interface
}

func newEnv(t *testing.T) *env {
	t.Helper()
	api := os.Getenv("FJORD_E2E_API")
	if api == "" {
		t.Skip("FJORD_E2E_API is required for e2e tests")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	cfg.Timeout = 30 * time.Second
	kube, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("kubernetes client: %v", err)
	}
	e := &env{api: strings.TrimRight(api, "/"), kube: kube}
	adminLogin.Do(func() {
		adminSession, adminLoginErr = e.login(os.Getenv("FJORD_E2E_USER"), os.Getenv("FJORD_E2E_PASSWORD"))
	})
	if adminLoginErr != nil {
		t.Fatalf("log in with FJORD_E2E_USER and FJORD_E2E_PASSWORD: %v", adminLoginErr)
	}
	e.session = adminSession
	return e
}

// One login serves all tests.
var (
	adminLogin    sync.Once
	adminSession  *http.Cookie
	adminLoginErr error
)

// login returns the session cookie of a user.
func (e *env) login(id, password string) (*http.Cookie, error) {
	body, err := json.Marshal(map[string]string{"id": id, "password": password})
	if err != nil {
		return nil, err
	}
	resp, err := apiClient.Post(e.api+"/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusOK {
		for _, cookie := range resp.Cookies() {
			if cookie.Name == "fjord_session" {
				return cookie, nil
			}
		}
	}
	return nil, fmt.Errorf("%d: %s", resp.StatusCode, raw)
}

// apiClient gives up on an API that does not answer, so that no test waits for ever. The slowest requests change
// a VPC in the cluster and take up to about a minute.
var apiClient = &http.Client{Timeout: 3 * time.Minute}

// request sends a JSON request and decodes a JSON response into out (when non-nil). It returns the status code,
// which is 0 when no answer came. Cleanups use it, as they have to go on after an error.
func (e *env) request(method, path string, body any, out any) (int, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, fmt.Errorf("encode %s %s: %w", method, path, err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.api+path, reader)
	if err != nil {
		return 0, fmt.Errorf("request %s %s: %w", method, path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(e.session)
	resp, err := apiClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read %s %s (%d): %w", method, path, resp.StatusCode, err)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s %s (%d): %w: %s", method, path, resp.StatusCode, err, raw)
		}
	}
	return resp.StatusCode, nil
}

// call is request that fails the test when no proper answer comes. It returns the status code.
func (e *env) call(t *testing.T, method, path string, body any, out any) int {
	t.Helper()
	status, err := e.request(method, path, body, out)
	if err != nil {
		t.Fatal(err)
	}
	return status
}

// cleanUpTimeout is how long a cleanup keeps trying one thing.
const cleanUpTimeout = 3 * time.Minute

// retry runs step every 3 seconds until it is done. After cleanUpTimeout it marks the test as failed but lets it
// go on, so that a cleanup still does the rest.
func retry(t *testing.T, what string, step func() (done bool, state string)) bool {
	t.Helper()
	for deadline := time.Now().Add(cleanUpTimeout); ; time.Sleep(3 * time.Second) {
		done, state := step()
		if done {
			return true
		}
		if time.Now().After(deadline) {
			t.Errorf("gave up on %s (last state: %s)", what, state)
			return false
		}
	}
}

// tryDelete sends one DELETE and says whether the object is gone, also when it was never there.
func (e *env) tryDelete(path string) (gone bool, state string) {
	status, err := e.request(http.MethodDelete, path, nil, nil)
	return status == http.StatusNoContent || status == http.StatusNotFound, fmt.Sprintf("%d %v", status, err)
}

// deleteUntilGone repeats a DELETE until the object is gone.
func (e *env) deleteUntilGone(t *testing.T, path string) bool {
	t.Helper()
	return retry(t, "deleting "+path, func() (bool, string) { return e.tryDelete(path) })
}

// releaseFloatingIP detaches a floating IP and gives it back.
func (e *env) releaseFloatingIP(t *testing.T, base, id string) {
	t.Helper()
	path := base + "/floating-ips/" + id
	retry(t, "releasing "+path, func() (bool, string) {
		status, err := e.request(http.MethodDelete, path+"/target", nil, nil)
		gone, state := e.tryDelete(path) // refused while it is attached
		return gone, fmt.Sprintf("detach: %d %v, release: %s", status, err, state)
	})
}

// mustCall is call that fails the test unless the status is want.
func (e *env) mustCall(t *testing.T, method, path string, body any, want int, out any) {
	t.Helper()
	var raw json.RawMessage
	got := e.call(t, method, path, body, &raw)
	if got != want {
		t.Fatalf("%s %s: expected %d, got %d: %s", method, path, want, got, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("decode %s %s: %v", method, path, err)
		}
	}
}

func (e *env) get(t *testing.T, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	t.Helper()
	if namespace == "" {
		return e.kube.Resource(gvr).Get(context.Background(), name, metav1.GetOptions{})
	}
	return e.kube.Resource(gvr).Namespace(namespace).Get(context.Background(), name, metav1.GetOptions{})
}

// list names the cluster-scoped objects of a kind.
func (e *env) list(gvr schema.GroupVersionResource) ([]string, error) {
	list, err := e.kube.Resource(gvr).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, item := range list.Items {
		names = append(names, item.GetName())
	}
	return names, nil
}

// eventually polls check until it returns true or the timeout passes.
func eventually(t *testing.T, timeout time.Duration, what string, check func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := ""
	for time.Now().Before(deadline) {
		ok, state := check()
		if ok {
			return
		}
		last = state
		time.Sleep(5 * time.Second)
	}
	t.Fatalf("timed out after %s waiting for %s (last state: %s)", timeout, what, last)
}

var (
	gvrVM  = schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}
	gvrVMI = schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}
	gvrDV  = schema.GroupVersionResource{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}
	gvrVPC = schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "vpcs"}
)

type vmView struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// createVM creates a CirrOS VM (public image, cirros/gocubsgo) and registers its deletion as cleanup.
// The name must be lower case letters, digits and dashes, which makes the ID known beforehand.
func (e *env) createVM(t *testing.T, project, name, subnetID string) string {
	t.Helper()
	return e.createVMAt(t, project, name, subnetID, "")
}

// createVMAt is createVM with a private IP to have, any when it is empty.
func (e *env) createVMAt(t *testing.T, project, name, subnetID, privateIP string) string {
	t.Helper()
	body := map[string]any{
		"name": name, "imageId": "platform-cirros", "machineTypeId": "small",
		"cloudInit": map[string]string{"username": "cirros", "password": "gocubsgo"},
	}
	if subnetID != "" {
		body["subnetId"] = subnetID
	}
	if privateIP != "" {
		body["privateIp"] = privateIP
	}
	var resp struct {
		Data vmView `json:"data"`
	}
	// Before the request, as the VM can be left behind when that fails. A 409 leaves none, and the name may then
	// be someone else's VM.
	id, refused := project+"-"+name, false
	t.Cleanup(func() {
		if !refused {
			e.deleteVM(t, project, id)
		}
	})
	var raw json.RawMessage
	status := e.call(t, http.MethodPost, "/projects/"+project+"/vms", body, &raw)
	refused = status == http.StatusConflict
	if status != http.StatusCreated {
		t.Fatalf("create vm %s: %d: %s", id, status, raw)
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Data.ID != id {
		t.Fatalf("created vm %q (%v), want %s", resp.Data.ID, err, id)
	}
	return id
}

// deleteVM deletes a VM, which may not exist, and waits until it is off.
func (e *env) deleteVM(t *testing.T, project, id string) {
	t.Helper()
	e.deleteUntilGone(t, "/projects/"+project+"/vms/"+id)
	retry(t, "waiting for VM "+id+" to be off", func() (bool, string) {
		if _, err := e.get(t, gvrVMI, vmNamespace, id); !apierrors.IsNotFound(err) {
			return false, fmt.Sprintf("vmi still present (%v)", err)
		}
		return true, ""
	})
}

func (e *env) waitRunning(t *testing.T, project, id string) {
	t.Helper()
	eventually(t, 6*time.Minute, "VM "+id+" to run", func() (bool, string) {
		var resp struct {
			Data struct {
				RuntimeStatus  string `json:"runtimeStatus"`
				FailureMessage string `json:"failureMessage"`
			} `json:"data"`
		}
		e.call(t, http.MethodGet, "/projects/"+project+"/vms/"+id, nil, &resp)
		if resp.Data.RuntimeStatus == "Failed" {
			t.Fatalf("VM %s failed: %s", id, resp.Data.FailureMessage)
		}
		return resp.Data.RuntimeStatus == "Running", resp.Data.RuntimeStatus
	})
}

// console logs into a CirrOS VM over the API's console WebSocket and runs commands.
type console struct {
	t    *testing.T
	conn *websocket.Conn
	out  chan string
	buf  strings.Builder
	// closeCode is the server's WebSocket close code, set before out is closed.
	closeCode int
}

func (e *env) openConsole(t *testing.T, project, id string) *console {
	t.Helper()
	return e.openStream(t, "/projects/"+project+"/vms/"+id+"/console/stream")
}

func (e *env) openStream(t *testing.T, path string) *console {
	t.Helper()
	u, err := url.Parse(e.api + path)
	if err != nil {
		t.Fatal(err)
	}
	u.Scheme = strings.Replace(u.Scheme, "http", "ws", 1)
	conn, _, err := websocket.DefaultDialer.Dial(u.String(), http.Header{"Cookie": {e.session.String()}})
	if err != nil {
		t.Fatalf("console %s: %v", path, err)
	}
	c := &console{t: t, conn: conn, out: make(chan string, 1024)}
	go func() {
		defer close(c.out)
		for {
			_, b, err := conn.ReadMessage()
			if err != nil {
				var closeErr *websocket.CloseError
				if errors.As(err, &closeErr) {
					c.closeCode = closeErr.Code
				}
				return
			}
			c.out <- string(b)
		}
	}()
	t.Cleanup(func() { _ = conn.Close() })
	return c
}

func (c *console) send(s string) {
	if err := c.conn.WriteMessage(websocket.BinaryMessage, []byte(s)); err != nil {
		c.t.Fatalf("console write: %v", err)
	}
}

func (c *console) waitFor(timeout time.Duration, subs ...string) string {
	deadline := time.After(timeout)
	for {
		for _, s := range subs {
			if strings.Contains(c.buf.String(), s) {
				return s
			}
		}
		select {
		case m, ok := <-c.out:
			if !ok {
				return ""
			}
			c.buf.WriteString(m)
		case <-deadline:
			return ""
		}
	}
}

// login waits for the guest to boot and logs in as cirros.
func (c *console) login() { c.loginAs("cirros", "gocubsgo") }

func (c *console) loginAs(user, password string) {
	deadline := time.Now().Add(4 * time.Minute)
	for time.Now().Before(deadline) {
		c.buf.Reset()
		c.send("\n")
		switch c.waitFor(10*time.Second, "login:", "$ ") {
		case "$ ":
			return
		case "login:":
			time.Sleep(time.Second)
			c.buf.Reset()
			c.send(user + "\n")
			if c.waitFor(10*time.Second, "assword:") == "" {
				continue
			}
			c.send(password + "\n")
			if c.waitFor(20*time.Second, "$ ") != "" {
				return
			}
		}
	}
	c.t.Fatalf("could not log in to the console: %q", c.buf.String())
}

// waitForDefaultRoute waits until the guest's DHCP lease has installed a default route.
func (c *console) waitForDefaultRoute() {
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if rc, _ := c.run("ip route | grep -q default", 10*time.Second); rc == 0 {
			return
		}
		time.Sleep(3 * time.Second)
	}
	_, out := c.run("ip addr; ip route", 10*time.Second)
	c.t.Fatalf("the guest never got a default route:\n%s", out)
}

// run executes cmd and returns its exit status and output.
func (c *console) run(cmd string, timeout time.Duration) (int, string) {
	c.buf.Reset()
	// The quotes split the marker in the echoed command line, so only the real output matches it.
	c.send(cmd + `; echo "__RC""=$?__"` + "\n")
	if c.waitFor(timeout, "__RC=") == "" {
		c.t.Fatalf("command %q did not finish: %q", cmd, c.buf.String())
	}
	c.waitFor(2*time.Second, "__\r", "__\n")
	text := strings.ReplaceAll(c.buf.String(), "\r", "")
	i := strings.Index(text, "__RC=")
	var rc int
	fmt.Sscanf(text[i:], "__RC=%d__", &rc)
	return rc, text[:i]
}

// requireVPCNetworking skips a test that needs VPC networking on a cluster installed without it.
func (e *env) requireVPCNetworking(t *testing.T) {
	t.Helper()
	var health struct {
		VPCNetworking *bool `json:"vpcNetworking"`
	}
	e.call(t, http.MethodGet, "/health", nil, &health)
	if health.VPCNetworking != nil && !*health.VPCNetworking {
		t.Skip("the cluster has no VPC networking")
	}
}
