package nodes

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// UsedKeyLife is how long the download key of a used join token works on: for the downloads after the join, and for
// the same join again when its answer was lost.
const UsedKeyLife = 15 * time.Minute

// questionKeyLife is that of the key which asks whether the public address is open.
const questionKeyLife = time.Minute

// OutsideUntil is until when a machine outside may need the public address: the end of the last invitation for one, or
// that of its download key once it is used. It is the zero time without any.
func (n *Nodes) OutsideUntil(ctx context.Context) (time.Time, error) {
	until, err := store.New(n.Pool).GetOutsideUntil(ctx, UsedKeyLife.Seconds())
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	return until, err
}

// EndedKey is a download key that ended before its expiry. The public ingress refuses it until then.
type EndedKey struct {
	// ID is the key id as text, 22 characters.
	ID    string
	Until time.Time
}

// IssuerKey is the public half of the key that signs the download keys.
func (n *Nodes) IssuerKey(ctx context.Context) (ed25519.PublicKey, error) {
	key, err := n.downloadKey(ctx)
	if err != nil {
		return nil, err
	}
	return key.Public().(ed25519.PublicKey), nil
}

// downloadKey signs the download keys in the join tokens, which the public ingress asks for at /join/sh and
// /join/nodes-agent. It is made at the first use, like the service key, and is never shown.
func (n *Nodes) downloadKey(ctx context.Context) (ed25519.PrivateKey, error) {
	q := store.New(n.Pool)
	seed, err := q.GetDownloadKey(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		fresh := make([]byte, ed25519.SeedSize)
		if _, err := io.ReadFull(n.Random, fresh); err != nil {
			return nil, err
		}
		made, err := q.PutDownloadKey(ctx, store.PutDownloadKeyParams{Seed: fresh, CreatedAt: n.now()})
		if err != nil {
			return nil, err
		}
		if made > 0 {
			n.Log.InfoContext(ctx, "a new key signs the download keys: those of join tokens from before do not work any more")
		}
		seed, err = q.GetDownloadKey(ctx) // of whoever was first
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// endKey ends the download key of a node's join token after a while, or at once with 0, unless it ends sooner already.
// One that ends at once is told when the write is done; the others KeepEnding tells.
func (n *Nodes) endKey(ctx context.Context, t *tx, node string, after time.Duration) error {
	now := n.now()
	rows, err := t.EndDownloadKey(ctx, store.EndDownloadKeyParams{NodeID: node, EndsAt: now.Add(after), Now: now})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if !row.EndsAt.After(now) {
			n.Log.InfoContext(ctx, "a download key ends", "node", node, "keyId", row.KeyID)
			t.ended = append(t.ended, EndedKey{ID: row.KeyID, Until: row.Until})
		}
	}
	return nil
}

// tellEnded passes keys on to EndKey.
func (n *Nodes) tellEnded(keys []EndedKey) {
	if n.EndKey == nil {
		return
	}
	for _, key := range keys {
		n.EndKey(key.ID, key.Until)
	}
}

// EndedKeys are the download keys that have ended and have not expired yet: what the public ingress has to refuse.
func (n *Nodes) EndedKeys(ctx context.Context) ([]EndedKey, error) {
	return n.ended(ctx, store.New(n.Pool), time.Time{}, n.now())
}

func (n *Nodes) ended(ctx context.Context, q *store.Queries, after, now time.Time) ([]EndedKey, error) {
	rows, err := q.ListEndedDownloadKeys(ctx, store.ListEndedDownloadKeysParams{After: after, Now: now})
	if err != nil {
		return nil, err
	}
	out := make([]EndedKey, len(rows))
	for i, row := range rows {
		out[i] = EndedKey{ID: row.KeyID, Until: row.Until}
	}
	return out, nil
}

// TellEnded tells EndKey of the download keys whose end has come since the last time, and forgets those that have
// expired. A key told twice does no harm.
func (n *Nodes) TellEnded(ctx context.Context) error {
	n.ending.Lock()
	defer n.ending.Unlock()
	now, q := n.now(), store.New(n.Pool)
	if err := q.DeleteEndedDownloadKeys(ctx, now); err != nil {
		return err
	}
	keys, err := n.ended(ctx, q, n.endedUntil, now)
	if err != nil {
		return err
	}
	n.tellEnded(keys)
	n.endedUntil = now
	return nil
}

// KeepEnding calls TellEnded every so often until ctx ends.
func (n *Nodes) KeepEnding(ctx context.Context, every time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		if err := n.TellEnded(ctx); err != nil && ctx.Err() == nil {
			n.Log.WarnContext(ctx, "the ended download keys cannot be told now", "error", err)
		}
	}
}
