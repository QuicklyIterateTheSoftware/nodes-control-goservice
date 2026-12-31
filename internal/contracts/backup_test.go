package contracts_test

import (
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func backupStates(t *testing.T, e *platform, laptop func() *docker) map[string]func() map[string]any {
	return map[string]func() map[string]any{
		"a Docker node ready for backup roles, asked by an admin": func() map[string]any {
			laptop()
			return map[string]any{"authorization": admin, "node": "laptop"}
		},
		"a Docker node ready for backup roles, asked without sign-in": func() map[string]any {
			laptop()
			return map[string]any{"node": "laptop"}
		},
		"a Docker node ready for backup roles, asked without role": func() map[string]any {
			laptop()
			return map[string]any{"authorization": nobody, "node": "laptop"}
		},
		"a Docker node configured as backup host and restore-test node, asked by an admin": func() map[string]any {
			d := laptop()
			e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/backup-store", map[string]any{"enabled": true}, nil)
			e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/restore-test", map[string]any{"enabled": true}, nil)
			d.member = map[string]any{"backupStore": map[string]any{"state": "running", "problem": nil}}
			d.report(t)
			return map[string]any{"authorization": admin, "node": "platform"}
		},
		"a node without Docker for backup roles, asked by an admin": func() map[string]any {
			laptop()
			return map[string]any{"authorization": admin, "node": "platform"}
		},
		"a Docker node ready for backup roles, asked with an invalid body": func() map[string]any {
			laptop()
			return map[string]any{"authorization": admin, "node": "laptop"}
		},
		"no such target for backup roles, asked by an admin": func() map[string]any {
			laptop()
			return map[string]any{"authorization": admin, "node": "nowhere"}
		},
		"a Docker node with port 443 in use for backup roles, asked by an admin": func() map[string]any {
			m := newManager(t, laptop())
			m.swarm["unmanaged"] = []any{
				map[string]any{
					"name":  "prod-public-ingress",
					"image": firstImage,
					"live": map[string]any{
						"replicas": 1,
						"labels":   map[string]string{},
						"networks": []string{},
						"dns":      []string{},
						"ports": []any{
							map[string]any{"target": 443, "published": 443, "protocol": "tcp", "mode": "host"},
						},
					},
				},
			}
			m.report(t)
			return map[string]any{"authorization": admin, "node": "laptop"}
		},
	}
}
