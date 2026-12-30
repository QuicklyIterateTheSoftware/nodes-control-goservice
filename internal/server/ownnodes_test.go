package server_test

import (
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	"qits.wohlben.eu/nodes-control-goservice/migrations"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

const ownNodes = "V0037__own_nodes.sql"

// The nodes of today go through the update as they are.
func TestTheUpdateKeepsTheNodes(t *testing.T) {
	cfg, err := pgxpool.ParseConfig(pgtest.Database(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	before := fstest.MapFS{}
	for _, name := range names {
		if name >= ownNodes {
			continue
		}
		data, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatal(err)
		}
		before[name] = &fstest.MapFile{Data: data}
	}
	if _, err := db.Migrate(t.Context(), pool, before, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO node (id, target_name, name, name_problem, address, public_key, signing_key, joined_at, revision) VALUES
		($1, 'laptop', 'laptop', NULL, '100.97.0.1', $3, $4, now(), 7), ($2, 'Old Box', NULL, 'not-a-dns-label', NULL, NULL, NULL, NULL, 0)`,
		testkit.ID(1), testkit.ID(2), testkit.Key("a"), testkit.SigningKey("a")); err != nil {
		t.Fatal(err)
	}
	rows := func() (out string) {
		t.Helper()
		if err := pool.QueryRow(t.Context(), "SELECT json_agg(n ORDER BY id)::text FROM node n").Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	was := rows()
	if _, err := db.Migrate(t.Context(), pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if is := rows(); is != was {
		t.Errorf("before %s\nafter  %s", was, is)
	}
	var linked int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM node n JOIN system_target s ON s.id = n.id AND s.node_id = n.id AND s.name = n.target_name").Scan(&linked); err != nil || linked != 2 {
		t.Errorf("%d targets are linked, %v", linked, err)
	}
}
