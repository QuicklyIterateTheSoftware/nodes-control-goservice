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
	}
}
