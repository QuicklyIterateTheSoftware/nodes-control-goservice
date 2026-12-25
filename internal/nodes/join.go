package nodes

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// The lifetime of a join token.
const (
	DefaultTTL = time.Hour
	MinTTL     = 5 * time.Minute
	MaxTTL     = 24 * time.Hour
)

const tokenPrefix = "qits_node_"

// keySeparator is between the secret of a join token and the service's public key. The key is for the agent, which
// checks with it that the control service has answered, and nobody else. It keeps it to itself: only an agent of before
// sends it along.
const keySeparator = "."

// tokenForm is the prefix and 32 random bytes in base64url.
var tokenForm = regexp.MustCompile(`^` + tokenPrefix + `[A-Za-z0-9_-]{43}$`)

func hash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// Invite makes a join token for a target. It is in the answer and nowhere else. With memory, the node
// gets that limit when it joins; with nil it keeps its own.
func (n *Nodes) Invite(ctx context.Context, target string, ttl time.Duration, memory *int32, by string) (apigen.JoinToken, error) {
	if ttl < MinTTL || ttl > MaxTTL {
		return apigen.JoinToken{}, Invalid("a join token works for %d to %d minutes", int(MinTTL.Minutes()), int(MaxTTL.Minutes()))
	}
	if memory != nil {
		if err := validMemory(*memory); err != nil {
			return apigen.JoinToken{}, err
		}
	}
	if target == "" {
		return apigen.JoinToken{}, Invalid("target is missing")
	}
	if _, err := n.Get(ctx, target); errors.Is(err, ErrUnknownNode) {
		// It can be new, or have a new name.
		if err := n.Sync(ctx); err != nil {
			n.Log.WarnContext(ctx, "qits-system cannot be asked for a target that is to join", "error", err)
			return apigen.JoinToken{}, ErrSystem
		}
	} else if err != nil {
		return apigen.JoinToken{}, err
	}
	key, err := n.serviceKey(ctx)
	if err != nil {
		return apigen.JoinToken{}, err
	}
	raw := make([]byte, 32)
	if _, err := io.ReadFull(n.Random, raw); err != nil {
		return apigen.JoinToken{}, err
	}
	token, expires := tokenPrefix+base64.RawURLEncoding.EncodeToString(raw), n.now().Add(ttl)
	node, err := n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		n.Log.InfoContext(ctx, "a join token is made", "node", node.ID, "target", node.TargetName, "expiresAt", expires, "by", by)
		if err := t.PutJoinToken(ctx, store.PutJoinTokenParams{NodeID: node.ID, TokenHash: hash(token), CreatedBy: by, ExpiresAt: expires, MemoryLimitMb: memory}); err != nil {
			return err
		}
		return t.tell(ctx, changeInvitation, node.ID)
	})
	if err != nil {
		return apigen.JoinToken{}, err
	}
	return apigen.JoinToken{Token: token + keySeparator + keyText(key), ExpiresAt: expires, Node: node,
		Line: "", // the server knows where its script is
	}, nil
}

// Uninvite takes a node's join token back.
func (n *Nodes) Uninvite(ctx context.Context, target, by string) (apigen.Node, error) {
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		n.Log.InfoContext(ctx, "a join token is taken back", "node", node.ID, "target", node.TargetName, "by", by)
		if err := t.DeleteJoinToken(ctx, node.ID); err != nil {
			return err
		}
		return t.tell(ctx, changeInvitation, node.ID)
	})
}

// redeemable is the token's row and its node, if keys may join with it: unused, or used by these very keys,
// whose answer was lost.
func (n *Nodes) redeemable(ctx context.Context, q *store.Queries, token string, keys Keys) (store.JoinToken, store.Node, error) {
	var node store.Node
	row, err := q.GetJoinToken(ctx, hash(token))
	if errors.Is(err, pgx.ErrNoRows) {
		return row, node, ErrTokenRefused
	}
	if err != nil {
		return row, node, err
	}
	if node, err = q.GetNode(ctx, row.NodeID); err != nil {
		return row, node, err
	}
	if !n.Now().Before(row.ExpiresAt) || row.UsedAt != nil && keysOf(node) != keys {
		return row, node, ErrTokenRefused
	}
	return row, node, nil
}

// Keys are the public keys of a machine: of its WireGuard tunnels, and of its agent's signatures.
type Keys struct{ Tunnel, Signing string }

// keysOf are the keys of a node that has joined, or empty ones.
func keysOf(node store.Node) Keys { return Keys{deref(node.PublicKey), deref(node.SigningKey)} }

// Join makes the machine with keys the node that token is for, and answers its peer list. Any failure
// leaves the token as it was.
func (n *Nodes) Join(ctx context.Context, token string, keys Keys) (list apigen.PeerList, err error) {
	if !validKey(keys.Tunnel) || !validKey(keys.Signing) {
		return list, errKey
	}
	token, _, _ = strings.Cut(token, keySeparator)
	if !tokenForm.MatchString(token) {
		return list, ErrTokenRefused
	}
	// Anybody may call this, so a wrong token does not get as far as the lock.
	if _, _, err := n.redeemable(ctx, store.New(n.Pool), token, keys); errors.Is(err, pgx.ErrNoRows) {
		return list, ErrTokenRefused // its node was deleted in between
	} else if err != nil {
		return list, err
	}
	err = n.write(ctx, func(t *tx) error {
		row, node, err := n.redeemable(ctx, t.Queries, token, keys)
		if err != nil {
			return err
		}
		if row.UsedAt == nil {
			if err := n.admit(ctx, t, node, keys); err != nil {
				return err
			}
			if row.MemoryLimitMb != nil {
				if err := t.SetMemoryLimit(ctx, store.SetMemoryLimitParams{ID: node.ID, MemoryLimitMb: *row.MemoryLimitMb}); err != nil {
					return err
				}
			}
			now := n.now()
			if err := t.UseJoinToken(ctx, store.UseJoinTokenParams{NodeID: node.ID, UsedAt: &now}); err != nil {
				return err
			}
		}
		list, err = n.peerList(ctx, t.Queries, node.ID, keys)
		return err
	})
	return list, err
}

// admit gives a node its keys, and an address if it has none.
func (n *Nodes) admit(ctx context.Context, t *tx, node store.Node, keys Keys) error {
	nodes, err := t.ListNodes(ctx)
	if err != nil {
		return err
	}
	taken, inUse := map[netip.Addr]bool{}, false
	for _, other := range nodes {
		if other.Address != nil {
			taken[*other.Address] = true
			inUse = inUse || other.ID != node.ID && (*other.PublicKey == keys.Tunnel || *other.SigningKey == keys.Signing)
		}
	}
	if inUse {
		return ErrKeyInUse
	}
	address := node.Address
	if address == nil {
		free, ok := n.Network.free(taken)
		if !ok {
			return ErrNetworkFull
		}
		address = &free
	}
	revision, err := t.change(ctx)
	if err != nil {
		return err
	}
	if err := t.forget(ctx, node.ID); err != nil {
		return err
	}
	if err := t.tell(ctx, changeJoined, node.ID); err != nil {
		return err
	}
	now := n.now()
	n.Log.InfoContext(ctx, "a node joins", "node", node.ID, "target", node.TargetName, "address", address, "publicKey", keys.Tunnel, "replaces", orNone(node.PublicKey))
	if err := t.JoinNode(ctx, store.JoinNodeParams{
		ID: node.ID, Address: address, PublicKey: &keys.Tunnel, SigningKey: &keys.Signing, JoinedAt: &now, Revision: revision,
	}); err != nil {
		return err
	}
	// What the old machine measured is not the new one's; after the node's row, as in Remove.
	return t.DeleteNodeResources(ctx, node.ID)
}
