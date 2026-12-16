package client

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// a second copy finds the door taken, and must leave the first one's access
// alone on its way out.
func TestOnlyAClosedDoorEndsTheProcess(t *testing.T) {
	dir := t.TempDir()
	port := freePort(t)
	settings := shareSetup + "door: {port: " + strconv.Itoa(port) + "}\n"
	if err := os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	hub := &fakeHub{}
	zrok := &fakeZrok{network: serve(t, hub)}
	first, err := newClient(dir, zrok)
	if err != nil {
		t.Fatal(err)
	}
	ctx, quit := context.WithCancel(context.Background())
	exited := make(chan error, 1)
	go func() { exited <- first.Run(ctx) }()

	req, err := http.NewRequest("GET", "http://127.0.0.1:"+strconv.Itoa(port)+"/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+callerKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the door answered %d", resp.StatusCode)
	}

	if _, err := newClient(dir, zrok); err == nil || !strings.Contains(err.Error(), "another copy may be running") {
		t.Fatalf("the second copy got %v", err)
	}
	if _, live, deletes := zrok.state(); len(live) != 1 || len(deletes) != 0 {
		t.Fatalf("the second copy touched zrok: live %v, deletes %v", live, deletes)
	}

	quit()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the client did not stop")
	}
	if _, live, _ := zrok.state(); len(live) != 0 {
		t.Fatalf("left registered after a normal exit: %v", live)
	}
}

func TestNothingElseEndsTheProcess(t *testing.T) {
	probe, err := net.Listen("tcp", net.JoinHostPort(doorHost, strconv.Itoa(defaultDoorPort)))
	if err != nil {
		t.Skipf("the default port is in use here: %v", err)
	}
	probe.Close()
	for name, content := range map[string]string{
		"no settings":          "",
		"broken settings":      "hub: [",
		"an unusable port":     shareSetup + "door: {port: 99999}\n",
		"a list it can't read": shareSetup,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if content != "" {
				if err := os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// a file where the directory for the list should be.
			if err := os.WriteFile(filepath.Join(dir, "runtime"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := newClient(dir, &fakeZrok{disabled: true})
			if err != nil {
				t.Fatal(err)
			}
			ctx, quit := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer quit()
			if err := c.Run(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}
