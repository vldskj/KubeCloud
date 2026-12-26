package httpapi

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

func TestVPCStaysWhenTheClusterDoesNotDeleteIt(t *testing.T) {
	store := &fakeCatalogStore{networks: []domain.Network{{ID: "platform-app", ProjectID: "platform", Name: "app"}},
		subnets: []domain.Subnet{{ID: "platform-app-a", ProjectID: "platform", NetworkID: "platform-app", Name: "a", Type: "private"}}}
	np := &recordingNetworkProvisioner{deleteErr: errors.New("no")}
	router := NewRouterWithDependencies(Dependencies{Store: store, NetworkProvisioner: np})
	del := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("DELETE", "/api/v1/projects/platform/networks/platform-app"+path, nil))
		return w
	}
	if w := del("/subnets/platform-app-a"); w.Code != 502 || !strings.Contains(w.Body.String(), "SUBNET_DEPROVISION_FAILED") || len(store.subnets) != 1 {
		t.Errorf("subnet: %d %s, %d rows", w.Code, w.Body, len(store.subnets))
	}
	np.deleteErr = nil
	if w := del("/subnets/platform-app-a"); w.Code != 204 || len(store.subnets) != 0 {
		t.Errorf("subnet again: %d, %d rows", w.Code, len(store.subnets))
	}
	np.deleteErr = errors.New("no")
	if w := del(""); w.Code != 502 || !strings.Contains(w.Body.String(), "NETWORK_DEPROVISION_FAILED") || len(store.networks) != 1 {
		t.Errorf("vpc: %d %s, %d rows", w.Code, w.Body, len(store.networks))
	}
	np.deleteErr = nil
	if w := del(""); w.Code != 204 || len(store.networks) != 0 {
		t.Errorf("vpc again: %d, %d rows", w.Code, len(store.networks))
	}
}

// The answer of the cluster may have been lost after it made the VPC.
func TestFailedVPCIsDeletedInTheClusterToo(t *testing.T) {
	const body = `{"name":"app","cidr":"10.8.0.0/16"}`
	store := &fakeCatalogStore{}
	np := &recordingNetworkProvisioner{createErr: errors.New("timeout")}
	router := NewRouterWithDependencies(Dependencies{Store: store, NetworkProvisioner: np})
	post := func() int {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/projects/platform/networks", strings.NewReader(body)))
		return w.Code
	}
	if code := post(); code != 502 || len(np.deletedNetworks) != 1 || len(store.networks) != 0 {
		t.Errorf("%d, deleted %v, rows %v", code, np.deletedNetworks, store.networks)
	}
	np.deleteErr = errors.New("timeout")
	if w := createNetworkRequest(router, body); w.Code != 502 || len(store.networks) != 1 || !strings.Contains(w.Body.String(), "delete it") {
		t.Errorf("not deleted either: %d %s, rows %v", w.Code, w.Body, store.networks)
	}
}

func TestFailedDiskKeepsItsRowUntilTheClusterDeletedIt(t *testing.T) {
	e := newSnapEnv()
	vol := e.volume(t, "data-01")
	e.prov.volumes.createErr, e.prov.snaps.createErr = errors.New("timeout"), errors.New("timeout")
	for _, fails := range []bool{false, true} {
		if fails {
			e.prov.deleteErr = errors.New("timeout")
		}
		volumes, snapshots := len(e.prov.volumes.deleted), len(e.prov.snaps.deleted)
		if code, body := e.do(t, http.MethodPost, "/volumes", `{"name":"lost","sizeGiB":1}`); code != 502 {
			t.Fatalf("volume: %d %v", code, body)
		}
		if code, body := e.do(t, http.MethodPost, "/snapshots", `{"name":"lost","volumeId":"`+vol+`"}`); code != 502 {
			t.Fatalf("snapshot: %d %v", code, body)
		}
		if len(e.prov.volumes.deleted) != volumes+1 || len(e.prov.snaps.deleted) != snapshots+1 {
			t.Error("the cluster was not asked to delete what it may have made")
		}
		if kept := slices.ContainsFunc(e.store.volumes, func(v domain.Volume) bool { return v.Name == "lost" }); kept != fails {
			t.Errorf("volume row kept: %v, want %v", kept, fails)
		}
		if kept := len(e.store.snapshots) == 1; kept != fails {
			t.Errorf("snapshot row kept: %v, want %v", kept, fails)
		}
	}
}

// Deleting something whose creation is still on its way to the cluster waits for that.
func TestDeleteWaitsForTheCreation(t *testing.T) {
	for _, c := range []struct{ name, create, body, item string }{
		{"volume", "/volumes", `{"name":"new","sizeGiB":1}`, "/volumes/platform-new-x"},
		{"snapshot", "/snapshots", `{"name":"new","volumeId":"VOL"}`, "/snapshots/platform-new-s"},
		{"vm", "/vms", `{"name":"new","imageId":"platform-cirros","machineTypeId":"small"}`, "/vms/platform-new"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newSnapEnv()
			vol := e.volume(t, "data-01")
			vm := domain.VirtualMachine{ID: "platform-new", ProjectID: "platform", Name: "new"}
			e.store.createdPlan = domain.VirtualMachineProvisioningPlan{VirtualMachine: vm}
			e.store.vms = append(e.store.vms, vm)
			entered, release := make(chan struct{}), make(chan struct{})
			e.prov.onCreate = func() { entered <- struct{}{}; <-release }
			created, deleted := make(chan int, 1), make(chan int, 1)
			go func() {
				code, _ := e.do(t, http.MethodPost, c.create, strings.Replace(c.body, "VOL", vol, 1))
				created <- code
			}()
			<-entered
			go func() {
				code, _ := e.do(t, http.MethodDelete, c.item, "")
				deleted <- code
			}()
			select {
			case code := <-deleted:
				t.Errorf("deleted before it was made: %d", code)
				deleted <- code
			case <-time.After(100 * time.Millisecond):
			}
			release <- struct{}{}
			if code := <-created; code != http.StatusCreated {
				t.Errorf("create: %d", code)
			}
			if code := <-deleted; code != http.StatusNoContent {
				t.Errorf("delete: %d", code)
			}
		})
	}
}

// timingProvisioner notes until when each deletion of a rollback may take.
type timingProvisioner struct {
	failingSubnetProvisioner
	until []time.Time
}

func (p *timingProvisioner) note(ctx context.Context) {
	until, _ := ctx.Deadline()
	p.until = append(p.until, until)
	time.Sleep(20 * time.Millisecond)
}

func (p *timingProvisioner) DeleteSubnet(ctx context.Context, vpc string, s domain.Subnet, public []domain.Subnet) error {
	p.note(ctx)
	return p.failingSubnetProvisioner.DeleteSubnet(ctx, vpc, s, public)
}

func (p *timingProvisioner) DeleteNetwork(ctx context.Context, n domain.Network) error {
	p.note(ctx)
	return p.failingSubnetProvisioner.DeleteNetwork(ctx, n)
}

// A subnet that is slow to go takes no time from the rest of the rollback, and a VPC that stays is not called gone.
func TestVPCRollbackSteps(t *testing.T) {
	const body = `{"name":"app","cidr":"10.20.0.0/16","subnets":[{"name":"a","cidr":"10.20.1.0/24"},{"name":"b","cidr":"10.20.2.0/24"},{"name":"c","cidr":"10.20.3.0/24"}]}`
	store := &fakeCatalogStore{}
	np := &timingProvisioner{failingSubnetProvisioner: failingSubnetProvisioner{failName: "c"}}
	router := NewRouterWithDependencies(Dependencies{Store: store, NetworkProvisioner: np})
	if w := createNetworkRequest(router, body); w.Code != 502 || !strings.Contains(w.Body.String(), "the vpc was not created") || len(store.networks) != 0 {
		t.Errorf("%d %s, rows %v", w.Code, w.Body, store.networks)
	}
	if len(np.until) != 4 { // c, b, a and the VPC
		t.Fatalf("%d deletions", len(np.until))
	}
	for i := 1; i < len(np.until); i++ {
		if np.until[i].Sub(np.until[i-1]) < 15*time.Millisecond {
			t.Errorf("deletion %d shares the time of the one before", i)
		}
	}
	np.deleteErr = errors.New("no")
	if w := createNetworkRequest(router, body); w.Code != 502 || !strings.Contains(w.Body.String(), "delete it") || len(store.networks) != 1 {
		t.Errorf("%d %s, rows %v", w.Code, w.Body, store.networks)
	}
}

// A client that stops in the middle of its body does not keep the project busy, and one that sent it all is not cut off.
func TestChangeWithAnUnfinishedBody(t *testing.T) {
	const wait = 100 * time.Millisecond
	ended := make(chan error, 1)
	a := newAccountTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			ended <- err
			return
		}
		select {
		case <-r.Context().Done():
			ended <- errors.New("cut off")
		case <-time.After(4 * wait):
			ended <- nil
		}
	}), AccountOptions{BodyWait: wait})
	server := httptest.NewServer(a.api)
	defer server.Close()
	for body, complete := range map[string]bool{"0123": false, "0123456789": true} {
		conn, err := net.Dial("tcp", server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "POST /api/v1/projects/mine/vms HTTP/1.1\r\nHost: x\r\nCookie: %s=token-member\r\nContent-Length: 10\r\n\r\n%s", sessionCookie, body)
		select {
		case err := <-ended:
			if (err == nil) != complete {
				t.Errorf("body %q: %v", body, err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("body %q: still running", body)
		}
	}
}

// deletedMeanwhile has lost each VPC by the time it is looked up.
type deletedMeanwhile struct{ *fakeCatalogStore }

func (deletedMeanwhile) GetNetwork(context.Context, string, string) (domain.Network, error) {
	return domain.Network{}, storepkg.ErrNotFound
}

func TestVPCDeletedBeforeItIsMade(t *testing.T) {
	np := &recordingNetworkProvisioner{}
	router := NewRouterWithDependencies(Dependencies{Store: deletedMeanwhile{&fakeCatalogStore{}}, NetworkProvisioner: np})
	if w := createNetworkRequest(router, `{"name":"app","cidr":"10.8.0.0/16"}`); w.Code != 404 || len(np.createdNetworks) != 0 {
		t.Errorf("%d %s, made %v", w.Code, w.Body, np.createdNetworks)
	}
}

// An upload is a change of its project from its first byte to its last, also through the audit log.
func TestUploadKeepsItsProject(t *testing.T) {
	const wait = 300 * time.Millisecond
	f := newUploadFixture(1 << 40)
	audit := &fakeAudit{}
	a := newAccountTest(t, f.router, AccountOptions{BodyWait: wait, Audit: audit})
	server := httptest.NewServer(a.api)
	defer server.Close()
	file := qcow2File(117440512, 300000)
	for name, finishes := range map[string]bool{"finished": true, "stalled": false} {
		_, image := f.register(t, "/api/v1/projects/mine/images", file, map[string]any{"name": name})
		conn, err := net.Dial("tcp", server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		upload := "/api/v1/projects/mine/images/" + image.ID + "/upload"
		fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: x\r\nCookie: %s=token-member\r\nContent-Length: %d\r\n\r\n", upload, sessionCookie, len(file))
		// It takes longer than wait as a whole, but goes on.
		rest := file
		for range 4 {
			if _, err := conn.Write(rest[:50000]); err != nil {
				t.Fatal(err)
			}
			rest = rest[50000:]
			time.Sleep(wait / 2)
		}
		a.want(a.send("root", "DELETE", "/api/v1/admin/projects/mine", ""), 409, "PROJECT_BUSY")
		status := http.StatusBadGateway
		if finishes {
			status = http.StatusNoContent
			if _, err := conn.Write(rest); err != nil {
				t.Fatal(err)
			}
		}
		answer, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if answer.StatusCode != status {
			t.Errorf("%s: %s, want %d", name, answer.Status, status)
		}
		// The answer may come before the request's end is written.
		found := false
		for range 100 {
			audit.mu.Lock()
			found = slices.ContainsFunc(audit.entries, func(e domain.AuditEntry) bool {
				return e.TargetID == image.ID && e.ProjectID == "mine" && e.UserID == "member" && e.Status == status
			})
			audit.mu.Unlock()
			if found {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !found {
			t.Errorf("%s: not in the audit log: %+v", name, audit.entries)
		}
	}
}

// A change goes on after its client has left, and its project cannot be deleted until it has ended.
func TestChangeOfAGoneClientKeepsItsProject(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	provisioner := &recordingProvisioner{onCreate: func() { close(entered); <-release }}
	a := newAccountTest(t, NewRouterWithProvisioner("test", &fakeCatalogStore{}, provisioner), AccountOptions{})
	left := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		go func() { <-r.Context().Done(); close(left) }()
		a.api.ServeHTTP(w, r)
	}))
	defer server.Close()
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	const body = `{"name":"data","sizeGiB":1}`
	fmt.Fprintf(conn, "POST /api/v1/projects/mine/volumes HTTP/1.1\r\nHost: x\r\nCookie: %s=token-member\r\nContent-Length: %d\r\n\r\n%s", sessionCookie, len(body), body)
	wait := func(what string, c chan struct{}) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(5 * time.Second):
			t.Fatal(what)
		}
	}
	wait("the volume is not being made", entered)
	conn.Close()
	wait("the server did not see the client leave", left)
	const project = "/api/v1/admin/projects/mine"
	a.want(a.send("root", "DELETE", project, ""), 409, "PROJECT_BUSY")
	close(release)
	for range 200 {
		if w := a.send("root", "DELETE", project, ""); !strings.Contains(w.Body.String(), "PROJECT_BUSY") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("the project stays busy after the change")
}
