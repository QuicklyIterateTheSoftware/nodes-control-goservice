package contracts_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/terminals"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const (
	noTerminal = "00000000-0000-4000-8000-0000000000fe"

	// terminalContainerID is the container of the states whose recorded openTerminal has it in the body. It is the id
	// that a recording shows in place of the state's own: qits-landing-app's pact has that one fixed in the body and
	// does not ask the state for it, as it does for a path (qits-5952). Any other id is a 404 for that pact.
	terminalContainerID = "00000000-0000-4000-8000-000000000001"
)

// managedReport is what laptop's agent says of the platform objects it manages.
func managedReport(now time.Time) map[string]any {
	ts := now.Add(-10 * time.Minute).UTC()
	return map[string]any{
		"lookedAt": now.Add(-time.Minute).UTC(),
		"images": []any{
			map[string]any{
				"id": "sha256:" + imageHash, "repository": "registry.qits.example.org/qits/example", "tag": "1",
				"digest":  "sha256:" + imageHash,
				"tags":    []any{"registry.qits.example.org/qits/example:1", "registry.qits.example.org/qits/example:latest"},
				"digests": []any{"registry.qits.example.org/qits/example@sha256:" + imageHash}, "sizeBytes": 104857600, "createdAt": ts, "containers": 1,
			},
		},
		"volumes": []any{
			map[string]any{
				"name": "nodes-" + containerID + "-work", "driver": "local",
				"mountpoint": "/var/lib/docker/volumes/nodes-" + containerID + "-work/_data",
				"sizeBytes":  4096, "unused": false, "kind": "container", "usedBy": []any{"nodes-" + containerID},
			},
		},
		"configs": []any{
			map[string]any{
				"id": "cfg0000000000000000000001", "name": "app-config", "createdAt": ts, "updatedAt": ts,
				"usedBy": []any{"dev-qits-example"},
			},
		},
		"secrets": []any{
			map[string]any{"name": "swarm-api-key"},
		},
	}
}

// managedAndTerminalStates are the provider states for node managed lists and terminals (nodes-20).
func managedAndTerminalStates(t *testing.T, e *platform, laptop func() *docker) map[string]func() map[string]any {
	// responder listens to laptop's wanted list and attaches a fake agent terminal stream for every WantedTerminal.
	responder := func(d *docker) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		e.leave = func() {
			cancel()
			d.Nodes.Terminals.CloseAll()
			<-done
		}
		go func() {
			defer close(done)
			etag := ""
			seen := map[string]bool{}
			for ctx.Err() == nil {
				req, _ := http.NewRequestWithContext(ctx, "GET", d.URL+wantedPath, nil)
				if etag != "" {
					req.Header.Set("If-None-Match", etag)
					req.Header.Set("Prefer", "wait=1")
				}
				h := d.Agent(t, testkit.ID(2), "laptop")
				req.Header.Set(h[0], h[1])
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					return
				}
				raw, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if res.StatusCode != 200 {
					continue
				}
				etag = res.Header.Get("ETag")
				var wl struct {
					Terminals []struct{ ID string }
				}
				_ = json.Unmarshal(raw, &wl)
				for _, wt := range wl.Terminals {
					if seen[wt.ID] {
						continue
					}
					seen[wt.ID] = true
					go func(id string) {
						pr, pw := io.Pipe()
						areq, _ := http.NewRequestWithContext(ctx, "POST", d.URL+"/nodes/api/agent/terminals/"+id, pr)
						ah := d.Agent(t, testkit.ID(2), "laptop")
						areq.Header.Set(ah[0], ah[1])
						ares, err := http.DefaultClient.Do(areq)
						if err != nil {
							_ = pw.Close()
							return
						}
						defer ares.Body.Close()
						defer pw.Close()
						_ = terminals.WriteFrame(pw, terminals.FrameReady, nil)
						for {
							f, err := terminals.ReadFrame(ares.Body)
							if err != nil || f.Kind == terminals.FrameClose {
								return
							}
						}
					}(wt.ID)
				}
			}
		}()
	}

	readyNode := func() *docker {
		d := laptop()
		d.member = map[string]any{"abilities": []any{"tmpfs", "swap", "process-sandbox", "terminal"}}
		d.report(t)
		return d
	}

	withRunningContainer := func(id string) *docker {
		d := readyNode()
		d.Must(t, serviceOfQits, "PUT", containersPath+"/"+id, containerRequest(), nil)
		d.seedLegacyVolumes(t, id, true)
		d.containers = []any{map[string]any{
			"id": id, "generation": 1, "consumer": "qits-workspaces", "state": "running", "health": "none",
			"image": "registry.example.org/workspace:1",
		}}
		d.report(t)
		return d
	}

	openLive := func(kind, container string) string {
		body := map[string]any{"kind": kind}
		if kind == "EXEC" {
			body["container"] = container
			body["shell"] = "sh"
		}
		var out struct{ ID string }
		e.Must(t, testkit.Admin, "POST", "/nodes/api/nodes/laptop/terminals", body, &out)
		return out.ID
	}

	return map[string]func() map[string]any{
		"a node with managed platform objects, asked by an admin": func() map[string]any {
			d := readyNode()
			d.Must(t, serviceOfQits, "PUT", containersPath+"/"+containerID, containerRequest(), nil)
			d.member["managed"] = managedReport(d.Clock.Now())
			d.report(t)
			return map[string]any{"authorization": admin, "node": "laptop"}
		},
		"a removed node whose machine had images, asked by an admin": func() map[string]any {
			d := readyNode()
			d.member["managed"] = managedReport(d.Clock.Now())
			d.report(t)
			e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/laptop", nil, nil)
			return map[string]any{"authorization": admin, "node": "laptop"}
		},
		"a node with managed platform objects, asked by its agent": func() map[string]any {
			d := readyNode()
			d.member["managed"] = managedReport(d.Clock.Now())
			d.report(t)
			return map[string]any{"agentToken": agent, "node": testkit.ID(2)}
		},
		"a node ready for a terminal, asked by an admin": func() map[string]any {
			d := withRunningContainer(terminalContainerID)
			responder(d)
			return map[string]any{"authorization": admin, "node": "laptop", "container": terminalContainerID}
		},
		"a node ready for a terminal, asked with an invalid request": func() map[string]any {
			withRunningContainer(containerID)
			return map[string]any{"authorization": admin, "node": "laptop"}
		},
		"a node with a live glances terminal, asked by an admin": func() map[string]any {
			d := withRunningContainer(containerID)
			responder(d)
			tid := openLive("GLANCES", "")
			return map[string]any{"authorization": admin, "node": "laptop", "terminal": tid}
		},
		"a live terminal to close, asked by an admin": func() map[string]any {
			d := withRunningContainer(containerID)
			responder(d)
			tid := openLive("GLANCES", "")
			return map[string]any{"authorization": admin, "terminal": tid}
		},
		"a node whose agent has no terminal ability, asked by an admin": func() map[string]any {
			laptop()
			return map[string]any{"authorization": admin, "node": "laptop"}
		},
		"a node with a stopped container, asked for a terminal": func() map[string]any {
			d := readyNode()
			d.Must(t, serviceOfQits, "PUT", containersPath+"/"+terminalContainerID, containerRequest(), nil)
			d.containers = []any{map[string]any{
				"id": terminalContainerID, "generation": 1, "consumer": "qits-workspaces", "state": "stopped", "health": "none",
				"image": "registry.example.org/workspace:1",
			}}
			d.report(t)
			return map[string]any{"authorization": admin, "node": "laptop", "container": terminalContainerID}
		},
		"a node at its terminal limit, asked by an admin": func() map[string]any {
			d := withRunningContainer(terminalContainerID)
			responder(d)
			for range terminals.DefaultMaxPerNode {
				openLive("EXEC", terminalContainerID)
			}
			return map[string]any{"authorization": admin, "node": "laptop", "container": terminalContainerID}
		},
		"a node without a docker agent, asked for a terminal": func() map[string]any {
			e.Sync(t, "platform", "laptop", "spare")
			return map[string]any{"authorization": admin, "node": "spare"}
		},
		"a node whose agent does not answer a terminal, asked by an admin": func() map[string]any {
			withRunningContainer(containerID)
			e.now.Store(e.hasty)
			return map[string]any{"authorization": admin, "node": "laptop"}
		},
		"no such terminal, asked by an admin": func() map[string]any {
			readyNode()
			return map[string]any{"authorization": admin, "node": "laptop", "terminal": noTerminal}
		},
		"a node with a pending terminal, asked by its agent": func() map[string]any {
			d := withRunningContainer(containerID)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			e.leave = func() {
				cancel()
				d.Nodes.Terminals.CloseAll()
				<-done
			}
			go func() {
				defer close(done)
				_, _, _ = d.Nodes.OpenTerminal(ctx, "laptop", apigen.TerminalRequest{Kind: apigen.TerminalKindExec, Container: containerID, Shell: "sh"}, testkit.Admin)
			}()
			for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
				if len(d.Nodes.Terminals.WantedFor(testkit.ID(2))) > 0 {
					break
				}
			}
			return map[string]any{"agentToken": agent, "node": testkit.ID(2)}
		},
	}
}
