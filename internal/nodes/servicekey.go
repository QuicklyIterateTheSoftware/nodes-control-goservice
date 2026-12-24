package nodes

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"io"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// ServiceKey signs what the agents are told, so that whoever is between, the public ingress too, cannot say anything
// else. It is made at the first use, and read each time: another task sees a new one at once.
func (n *Nodes) ServiceKey(ctx context.Context) (ed25519.PrivateKey, error) {
	q := store.New(n.Pool)
	seed, err := q.GetServiceKey(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		fresh := make([]byte, ed25519.SeedSize)
		if _, err := io.ReadFull(n.Random, fresh); err != nil {
			return nil, err
		}
		made, err := q.PutServiceKey(ctx, store.PutServiceKeyParams{Seed: fresh, CreatedAt: n.now()})
		if err != nil {
			return nil, err
		}
		if made > 0 {
			n.Log.WarnContext(ctx, "a new key signs what the agents are told: those that know another one take it at the private address only",
				"publicKey", keyText(ed25519.NewKeyFromSeed(fresh)))
		}
		seed, err = q.GetServiceKey(ctx) // of whoever was first
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// keyText is the public half as it stands in a join token.
func keyText(key ed25519.PrivateKey) string {
	return base64.RawURLEncoding.EncodeToString(key.Public().(ed25519.PublicKey))
}
