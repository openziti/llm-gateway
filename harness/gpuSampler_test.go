package harness

import (
	"context"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/michaelquigley/df/dd"
)

func TestGPUReporting(t *testing.T) {
	t.Setenv("HARNESS_TEST_STATE", t.TempDir()+"/state.json")
	cfg, err := loadTestConfig(t, `listen: '127.0.0.1:0'
token: harness-test-token
state: ${HARNESS_TEST_STATE}
engines:
  - name: all
    systemd: {units: [model.service]}
  - name: cpu
    gpus: []
    systemd: {units: [cpu.service]}
  - name: explicit
    gpus: [4]
    systemd: {units: [extra.service]}
`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Engines[0].GPUs != nil || cfg.Engines[1].GPUs == nil || len(cfg.Engines[1].GPUs) != 0 {
		t.Fatalf("omitted gpus and [] did not bind distinctly: %+v", cfg.Engines)
	}
	for _, available := range []bool{true, false} {
		name := "with nvidia-smi"
		if !available {
			name = "missing nvidia-smi"
		}
		t.Run(name, func(t *testing.T) {
			exec := func(_ context.Context, name string, args ...string) ([]byte, error) {
				switch name {
				case "systemctl":
					if len(args) != 6 || args[1] != "show" {
						t.Fatalf("unexpected systemctl arguments: %v", args)
					}
					return []byte("LoadState=loaded\nActiveState=active\nControlGroup=/engines/" + args[5] + "\n"), nil
				case "nvidia-smi":
					if !available {
						return nil, os.ErrNotExist
					}
					switch strings.Join(args, " ") {
					case gpuQuery + " " + csvFormat:
						return []byte("2, GPU-two, Fake NVIDIA, 1000, 8192, 14\n"), nil
					case processQuery + " " + csvFormat:
						return []byte("GPU-two, 101, 250\nGPU-two, 102, 100\nGPU-two, 103, 500\n"), nil
					}
				}
				t.Fatalf("unexpected command: %s %v", name, args)
				return nil, nil
			}
			readFile := func(name string) ([]byte, error) {
				switch name {
				case "/proc/101/cgroup":
					return []byte("0::/engines/model.service\n"), nil
				case "/proc/102/cgroup":
					return []byte("0::/engines/model.service/child\n"), nil
				case "/proc/103/cgroup":
					return []byte("0::/engines/model.service-other\n"), nil
				default:
					t.Fatalf("unexpected cgroup read: %s", name)
					return nil, nil
				}
			}
			server, err := newServer(t.Context(), cfg, exec, readFile)
			if err != nil {
				t.Fatal(err)
			}
			server.sampler.latest, err = server.sampler.sample(t.Context())
			if available && err != nil || !available && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected sample error: %v", err)
			}
			response := send(server.handler(false), http.MethodGet, statePath, testToken, "")
			if response.Code != http.StatusOK {
				t.Fatalf("state returned %d: %s", response.Code, response.Body)
			}
			state, err := dd.NewJSON[State](response.Body.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			if available {
				first := state.GPUs[0]
				if len(state.GPUs) != 2 || first.Index != 2 || first.OtherMiB == nil || *first.OtherMiB != 650 ||
					first.MemoryUsedMiB == nil || *first.MemoryUsedMiB != 1000 || first.UtilizationPct == nil || *first.UtilizationPct != 14 ||
					!reflect.DeepEqual(state.Engines[0].GPUs, []int{2, 4}) {
					t.Fatalf("unexpected sampled state: %s", response.Body)
				}
			} else if len(state.GPUs) != 1 || !reflect.DeepEqual(state.Engines[0].GPUs, []int{4}) {
				t.Fatalf("unexpected fallback state: %s", response.Body)
			}
			declared := state.GPUs[len(state.GPUs)-1]
			if declared.Index != 4 || declared.MemoryUsedMiB != nil || declared.MemoryTotalMiB != nil || declared.OtherMiB != nil ||
				declared.UtilizationPct != nil || !reflect.DeepEqual(state.Engines[1].GPUs, []int{}) {
				t.Fatalf("unexpected declared-only state: %s", response.Body)
			}
		})
	}
}
