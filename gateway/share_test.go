package gateway

import (
	"errors"
	"net"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/openziti/zrok/v2/environment/env_core"
	"github.com/openziti/zrok/v2/sdk/golang/sdk"
)

type fakeZrokShareOps struct {
	createdToken string
	created      []*sdk.ShareRequest
	listenerErr  error
	listener     *fakeShareListener
	deleted      int
	mode         string
	modeErr      error
}

func (f *fakeZrokShareOps) ShareMode(env_core.Root, string) (string, error) {
	return f.mode, f.modeErr
}

func (f *fakeZrokShareOps) CreateShare(_ env_core.Root, request *sdk.ShareRequest) (*sdk.Share, error) {
	f.created = append(f.created, request)
	return &sdk.Share{Token: f.createdToken}, nil
}

func (f *fakeZrokShareOps) NewListener(string, env_core.Root) (net.Listener, error) {
	if f.listenerErr != nil {
		return nil, f.listenerErr
	}
	if f.listener == nil {
		f.listener = &fakeShareListener{}
	}
	return f.listener, nil
}

func (f *fakeZrokShareOps) DeleteShare(env_core.Root, *sdk.Share) error {
	f.deleted++
	return nil
}

type fakeShareListener struct {
	closed int
}

func (*fakeShareListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (f *fakeShareListener) Close() error {
	f.closed++
	return nil
}
func (*fakeShareListener) Addr() net.Addr { return fakeShareAddr("zrok") }

type fakeShareAddr string

func (a fakeShareAddr) Network() string { return string(a) }
func (a fakeShareAddr) String() string  { return string(a) }

func TestPersistentShareLifecycleRedactsSuppliedToken(t *testing.T) {
	logs := captureGatewayLogs(t)
	const token = "persistent-share-token-sentinel"
	ops := &fakeZrokShareOps{}

	share, err := newShareFromToken(nil, token, ops)
	if err != nil {
		t.Fatal(err)
	}
	if generatedToken, generated := share.GeneratedToken(); generated || generatedToken != "" {
		t.Fatalf("GeneratedToken() = %q, %v for supplied token", generatedToken, generated)
	}
	logZrokServing(share)
	if err := share.Close(); err != nil {
		t.Fatal(err)
	}

	output := logs.String()
	if strings.Contains(output, token) || !strings.Contains(output, "persistent zrok share") {
		t.Fatalf("persistent share lifecycle logs = %q", output)
	}
	if len(ops.created) != 0 {
		t.Fatalf("a share attached by token asked zrok to create %d shares", len(ops.created))
	}
	if ops.listener.closed != 1 {
		t.Fatalf("listener closes = %d, want 1", ops.listener.closed)
	}
}

func TestPersistentShareListenerFailureRedactsSuppliedToken(t *testing.T) {
	logs := captureGatewayLogs(t)
	const token = "failed-persistent-share-token-sentinel"
	ops := &fakeZrokShareOps{listenerErr: errors.New("listener failed")}

	share, err := newShareFromToken(nil, token, ops)
	if err == nil || share != nil {
		t.Fatalf("newShareFromToken() = %#v, %v, want failure", share, err)
	}
	if output := logs.String() + err.Error(); strings.Contains(output, token) {
		t.Fatalf("persistent share failure exposed token: %q", output)
	}
}

func TestRequirePrivateShare(t *testing.T) {
	const token = "required-private-share-token-sentinel"
	unreachable := &url.Error{Op: "Get", URL: "https://zrok.example/api/v2/detail/share/" + token, Err: errors.New("connection refused")}
	for _, test := range []struct {
		name string
		ops  fakeZrokShareOps
		want string // empty when the share is accepted
	}{
		{"private", fakeZrokShareOps{mode: "private"}, ""},
		{"public", fakeZrokShareOps{mode: "public"}, "mode is 'public'"},
		{"unreadable", fakeZrokShareOps{modeErr: unreachable}, "connection refused"},
		{"unreported", fakeZrokShareOps{}, "zrok reported none"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := requirePrivateShare(nil, token, &test.ops)
			if test.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got error %v, want %q", err, test.want)
			}
			if strings.Contains(err.Error(), token) {
				t.Fatalf("error exposed the token: %v", err)
			}
		})
	}
}

func TestGeneratedShareTokenRemainsOperatorOutput(t *testing.T) {
	logs := captureGatewayLogs(t)
	const token = "generated-share-token-sentinel"
	ops := &fakeZrokShareOps{createdToken: token}

	share, err := newShare(nil, "private", nil, ops)
	if err != nil {
		t.Fatal(err)
	}
	if generatedToken, generated := share.GeneratedToken(); !generated || generatedToken != token {
		t.Fatalf("GeneratedToken() = %q, %v", generatedToken, generated)
	}
	logZrokServing(share)
	if err := share.Close(); err != nil {
		t.Fatal(err)
	}
	if output := logs.String(); !strings.Contains(output, token) {
		t.Fatalf("generated share token missing from operator output: %q", output)
	}
}

func TestCreatedSharesAreClosed(t *testing.T) {
	grants := []string{"colleague@example.com", "friend@example.com"}
	for _, test := range []struct {
		mode   string
		want   sdk.ShareMode
		grants []string
	}{
		{"", sdk.PrivateShareMode, grants},
		{"private", sdk.PrivateShareMode, grants},
		{"public", sdk.PublicShareMode, grants},
		{"private", sdk.PrivateShareMode, nil},
	} {
		ops := &fakeZrokShareOps{createdToken: "token"}
		if _, err := newShare(nil, test.mode, test.grants, ops); err != nil {
			t.Fatal(err)
		}
		if len(ops.created) != 1 {
			t.Fatalf("mode %q made %d create requests, want 1", test.mode, len(ops.created))
		}
		got := ops.created[0]
		if got.ShareMode != test.want || got.PermissionMode != sdk.ClosedPermissionMode || !slices.Equal(got.AccessGrants, test.grants) {
			t.Errorf("mode %q asked for a %s share, %s, granting %v; want %s, closed, granting %v",
				test.mode, got.ShareMode, got.PermissionMode, got.AccessGrants, test.want, test.grants)
		}
	}
}

func TestAccessGrantsFromConfig(t *testing.T) {
	// no zrok environment here, so nothing in this test can reach the real
	// service.
	t.Setenv("HOME", t.TempDir())
	cfg, err := LoadConfig(writeTestConfig(t, "zrok:\n  share:\n    enabled: true\n    access_grants: [colleague@example.com]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if grants := cfg.Zrok.Share.AccessGrants; !slices.Equal(grants, []string{"colleague@example.com"}) {
		t.Fatalf("access grants = %v", grants)
	}
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	g.cleanup()

	cfg.Zrok.Share.Token = "persistent"
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "zrok.share.access_grants cannot be used with zrok.share.token") {
		t.Fatalf("New() with access_grants beside a token = %v", err)
	}
}
