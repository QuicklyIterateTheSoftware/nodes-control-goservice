package nodes

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"slices"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// SignJoin signs the exact answer to the exact request of a join. docs/contract.md, section 5, has the form.
func (n *Nodes) SignJoin(ctx context.Context, request, answer []byte) (string, error) {
	key, err := n.serviceKey(ctx)
	if err != nil {
		return "", err
	}
	asked, answered := sha256.Sum256(request), sha256.Sum256(answer)
	return base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, slices.Concat([]byte("nodes join\n"), asked[:], answered[:]))), nil
}

// serviceKey signs what a new machine is told, so that the public ingress, which is between, cannot say anything
// else. It is made at the first use, and read each time: another task sees a new one at once.
func (n *Nodes) serviceKey(ctx context.Context) (ed25519.PrivateKey, error) {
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
			n.Log.WarnContext(ctx, "a new key signs the answers to joins: join tokens from before do not work any more",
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
