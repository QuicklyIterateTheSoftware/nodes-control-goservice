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
	"qits.wohlben.eu/qits-integrations-golib/downloadkey"
)

// The lifetime of a join token.
const (
	DefaultTTL = time.Hour
	MinTTL     = 5 * time.Minute
	MaxTTL     = 24 * time.Hour
)

// TokenPrefix starts every join token.
const TokenPrefix = "qits_node_"

// keyEnd is after the download key, which stands between the prefix and the secret of a join token. The public ingress
// asks for the key at /join/sh and /join/nodes-agent; it lets nobody join, which takes the secret.
const keyEnd = "~"

// keySeparator is between the secret of a join token and the service's public key. The key is for the agent, which
// checks with it that the control service has answered, and nobody else. It keeps it to itself: only an agent of before
// sends it along.
const keySeparator = "."

// tokenForm is the prefix and 32 random bytes in base64url: what the hash is of.
var tokenForm = regexp.MustCompile(`^` + TokenPrefix + `[A-Za-z0-9_-]{43}$`)

func hash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// JoinScript is an immutable rendered join script stored alongside a join token so open invitations keep working across
// nodes-control releases.
type JoinScript struct {
	SHA256       string
	AgentVersion string
	Script       string
}

// Invite makes a join token for a node, or with create for a new one of that name. It is in the answer and nowhere else. With memory, the node
// gets that limit when it joins; with nil it keeps its own. script, when non-nil, is stored in join_script and referenced
// by the token in the same transaction. open is for a machine outside, and nil for one inside: it
// returns once the public address answers with key, a download key of no token, and has to keep it open until Invite
// returns. When it fails, no node and no token is made, and an earlier token still works.
func (n *Nodes) Invite(ctx context.Context, target string, create bool, ttl time.Duration, memory *int32, by string, script *JoinScript, open func(ctx context.Context, key string) error) (apigen.JoinToken, error) {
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
	if create {
		if err := validName(target); err != nil {
			return apigen.JoinToken{}, err
		}
		n.lookForTarget(ctx)
		if _, err := n.Get(ctx, target); err == nil {
			return apigen.JoinToken{}, ErrNodeNameTaken // before the public address opens
		} else if !errors.Is(err, ErrUnknownNode) {
			return apigen.JoinToken{}, err
		}
	} else if existing, err := n.Get(ctx, target); errors.Is(err, ErrUnknownNode) {
		// It can be new, or have a new name.
		if err := n.Sync(ctx); err != nil {
			n.Log.WarnContext(ctx, "qits-system cannot be asked for a target that is to join", "error", err)
			return apigen.JoinToken{}, ErrSystem
		}
		if existing, err := n.Get(ctx, target); err != nil {
			return apigen.JoinToken{}, err
		} else if existing.Kind == apigen.NodeKindPublicEndpoint {
			return apigen.JoinToken{}, ErrPublicEndpointUnsupported
		}
	} else if err != nil {
		return apigen.JoinToken{}, err
	} else if existing.Kind == apigen.NodeKindPublicEndpoint {
		return apigen.JoinToken{}, ErrPublicEndpointUnsupported
	}
	key, err := n.serviceKey(ctx)
	if err != nil {
		return apigen.JoinToken{}, err
	}
	issuer, err := n.downloadKey(ctx)
	if err != nil {
		return apigen.JoinToken{}, err
	}
	raw := make([]byte, 32+16) // the secret, and the download key's id
	if _, err := io.ReadFull(n.Random, raw); err != nil {
		return apigen.JoinToken{}, err
	}
	outside := open != nil
	if outside {
		var question [16]byte
		if _, err := io.ReadFull(n.Random, question[:]); err != nil {
			return apigen.JoinToken{}, err
		}
		if err := open(ctx, downloadkey.Issue(issuer, question, n.now().Add(questionKeyLife))); err != nil {
			return apigen.JoinToken{}, err
		}
	}
	token, expires := TokenPrefix+base64.RawURLEncoding.EncodeToString(raw[:32]), n.now().Add(ttl)
	id := [16]byte(raw[32:])
	keyID, download := downloadkey.IDText(id), downloadkey.Issue(issuer, id, expires)
	var out apigen.Node
	err = n.write(ctx, func(t *tx) error {
		if create {
			if target, err = n.newNode(ctx, t, target, by); err != nil {
				return err
			}
		}
		node, err := find(ctx, t.Queries, target)
		if err != nil {
			return err
		}
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a join token is made", "node", node.ID, "target", node.TargetName, "expiresAt", expires, "keyId", keyID, "outside", outside, "by", by)
		if err := n.endKey(ctx, t, node.ID, 0); err != nil { // of the token it replaces
			return err
		}
		var scriptSHA *string
		if script != nil {
			if err := t.PutJoinScript(ctx, store.PutJoinScriptParams{
				Sha256: script.SHA256, AgentVersion: script.AgentVersion, Script: script.Script, CreatedAt: n.now(),
			}); err != nil {
				return err
			}
			scriptSHA = &script.SHA256
		}
		if err := t.PutJoinToken(ctx, store.PutJoinTokenParams{
			NodeID: node.ID, TokenHash: hash(token), CreatedBy: by, ExpiresAt: expires, MemoryLimitMb: memory, KeyID: &keyID, KeyExpiresAt: &expires, Outside: &outside, ScriptSha256: scriptSHA,
		}); err != nil {
			return err
		}
		if err := t.tell(ctx, changeInvitation, node.ID); err != nil {
			return err
		}
		out, err = n.viewOf(ctx, t.Queries, node.ID)
		return err
	})
	if err != nil {
		return apigen.JoinToken{}, err
	}
	full := TokenPrefix + download + keyEnd + strings.TrimPrefix(token, TokenPrefix) + keySeparator + keyText(key)
	return apigen.JoinToken{Token: full, ExpiresAt: expires, Node: out,
		Line: "", // the server knows where its script is
	}, nil
}

// JoinScript returns the stored join script for sha256, or false when unknown.
func (n *Nodes) JoinScript(ctx context.Context, sha256 string) (string, bool, error) {
	script, err := store.New(n.Pool).GetJoinScript(ctx, sha256)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return script, true, nil
}

// HasJoinScriptAgentVersion reports whether any stored join script pins version.
func (n *Nodes) HasJoinScriptAgentVersion(ctx context.Context, version string) (bool, error) {
	return store.New(n.Pool).HasJoinScriptAgentVersion(ctx, version)
}

// Uninvite takes a node's join token back.
func (n *Nodes) Uninvite(ctx context.Context, target, by string) (apigen.Node, error) {
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a join token is taken back", "node", node.ID, "target", node.TargetName, "by", by)
		if err := n.endKey(ctx, t, node.ID, 0); err != nil {
			return err
		}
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
	token = secretOf(token)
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
			if err := n.endKey(ctx, t, node.ID, UsedKeyLife); err != nil {
				return err
			}
			now := n.now() // not before the key's: at OutsideUntil the key has ended, and TellEnded finds it
			if err := t.UseJoinToken(ctx, store.UseJoinTokenParams{NodeID: node.ID, UsedAt: &now}); err != nil {
				return err
			}
		}
		list, err = n.peerList(ctx, t.Queries, node.ID, keys)
		return err
	})
	return list, err
}

// secretOf is what the hash of a token is of: without the download key and its "~" before the secret, and without the
// service's key after it. The download key has dots, so it goes first. A token of before has no download key.
func secretOf(token string) string {
	if rest, ok := strings.CutPrefix(token, TokenPrefix); ok {
		if _, secret, found := strings.Cut(rest, keyEnd); found {
			token = TokenPrefix + secret
		}
	}
	token, _, _ = strings.Cut(token, keySeparator)
	return token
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
	// A device can have the key too, and that of a removed one never gets in again.
	if _, err := t.GetDeviceByKey(ctx, keys.Tunnel); err == nil {
		inUse = true
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if inUse {
		return ErrKeyInUse
	}
	if err := t.lockWorkload(ctx); err != nil {
		return err
	}
	address := node.Address
	if address == nil {
		free, ok := n.Network.free(taken)
		if !ok {
			return ErrNetworkFull
		}
		address = &free
	}
	if deref(node.PublicKey) != keys.Tunnel { // the same machine keeps it
		if err := n.loseEntrance(ctx, t, node, lostNewKeys); err != nil {
			return err
		}
	}
	revision, err := t.change(ctx)
	if err != nil {
		return err
	}
	if err := t.forget(ctx, node.ID); err != nil {
		return err
	}
	if err := n.queueAutoShares(ctx, t, node, keys); err != nil {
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
	if err := t.DeleteNodeResources(ctx, node.ID); err != nil {
		return err
	}
	if deref(node.PublicKey) != keys.Tunnel {
		if err := t.ForgetDocker(ctx, node.ID); err != nil {
			return err
		}
	}
	return n.dockerAway(ctx, t, node.ID)
}
