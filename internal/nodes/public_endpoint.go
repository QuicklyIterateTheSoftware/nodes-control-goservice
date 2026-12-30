package nodes

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/netip"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
	"qits.wohlben.eu/qits-integrations-golib/downloadkey"
)

// Node kinds.
const (
	KindNode           = "node"
	KindPublicEndpoint = "public-endpoint"
)

// PublicEndpointTokenPrefix starts every one-time public-endpoint enrollment token.
const PublicEndpointTokenPrefix = "qits_pe_"

// DefaultManagementPort is the default port for public-ingress-mgmt/1 mTLS management.
const DefaultManagementPort int32 = 8443

const maxCertDERBytes = 16 << 10

// Public-endpoint refusals.
var (
	ErrPublicEndpointUnsupported = refusal("public-endpoint-unsupported", "this operation does not apply to a public-endpoint node")
	ErrNotPublicEndpoint         = refusal("not-a-public-endpoint", "this node is not a public-endpoint")
	ErrEnrollmentNotOpen         = refusal("enrollment-not-open", "this public-endpoint has no open enrollment")
	ErrHMACMismatch              = refusal("hmac-mismatch", "the enrollment HMAC does not match")
)

func isPublicEndpoint(node store.Node) bool { return node.Kind == KindPublicEndpoint }

func requireOrdinaryNode(node store.Node) error {
	if isPublicEndpoint(node) {
		return ErrPublicEndpointUnsupported
	}
	return nil
}

// publicIPv4 parses a public IPv4 address (no IPv6, private, CGNAT, loopback, or zone).
func publicIPv4(raw string) (netip.Addr, error) {
	a, err := netip.ParseAddr(raw)
	if err != nil || a.Zone() != "" || a.Is4In6() || !a.Is4() {
		return a, Invalid("%.80q is no IPv4 address", raw)
	}
	if !isPublic(a) {
		return a, Invalid("%s is no public IPv4 address", a)
	}
	return a, nil
}

// PublicEndpointCreate holds validated input for CreatePublicEndpoint.
type PublicEndpointCreate struct {
	Name           string
	Addresses      []string
	ManagementPort int32
	TTL            time.Duration
	Outside        bool
	PinnedVersion  string
}

// PublicEndpointCreated is returned by CreatePublicEndpoint.
type PublicEndpointCreated struct {
	Node            apigen.Node
	EnrollToken     string
	EnrollExpiresAt time.Time
	PinnedVersion   string
	DownloadKey     string
}

// CreatePublicEndpoint creates a public-endpoint node with its public IPv4 addresses and one-time enrollment token.
// script, when non-nil (for outside=true), is stored in join_script and referenced by public_endpoint.script_sha256.
// open is for outside=true (opens /join and waits until it answers with a question download key); nil for outside=false.
func (n *Nodes) CreatePublicEndpoint(
	ctx context.Context,
	req PublicEndpointCreate,
	by string,
	script *JoinScript,
	open func(ctx context.Context, key string) error,
) (PublicEndpointCreated, error) {
	if err := validName(req.Name); err != nil {
		return PublicEndpointCreated{}, err
	}
	if len(req.Addresses) == 0 || len(req.Addresses) > maxPublicAddresses {
		return PublicEndpointCreated{}, Invalid("addresses must contain 1 to %d public IPv4 addresses", maxPublicAddresses)
	}
	addrs := make([]netip.Addr, 0, len(req.Addresses))
	for _, raw := range req.Addresses {
		addr, err := publicIPv4(raw)
		if err != nil {
			return PublicEndpointCreated{}, err
		}
		if slices.Contains(addrs, addr) {
			return PublicEndpointCreated{}, Invalid("%s is listed twice", addr)
		}
		addrs = append(addrs, addr)
	}
	port := req.ManagementPort
	if port == 0 {
		port = DefaultManagementPort
	}
	if err := validPort(port); err != nil {
		return PublicEndpointCreated{}, err
	}
	ttl := req.TTL
	if ttl == 0 {
		ttl = DefaultTTL
	}
	if ttl < MinTTL || ttl > MaxTTL {
		return PublicEndpointCreated{}, Invalid("ttlMinutes must be %d to %d minutes", int(MinTTL.Minutes()), int(MaxTTL.Minutes()))
	}
	if req.PinnedVersion == "" {
		return PublicEndpointCreated{}, Invalid("pinnedVersion is missing")
	}

	// Pre-check name and gateway budget before opening the public door.
	if _, err := n.Get(ctx, req.Name); err == nil {
		return PublicEndpointCreated{}, ErrNodeNameTaken
	} else if !errors.Is(err, ErrUnknownNode) {
		return PublicEndpointCreated{}, err
	}

	raw := make([]byte, 32+16) // 32B enroll secret + 16B download key id
	if _, err := io.ReadFull(n.Random, raw); err != nil {
		return PublicEndpointCreated{}, err
	}
	enrollToken := PublicEndpointTokenPrefix + base64.RawURLEncoding.EncodeToString(raw[:32])
	tokenHash := hash(enrollToken)

	var (
		download string
		keyID    *string
		keyExp   *time.Time
	)
	expires := n.now().Add(ttl)
	if req.Outside {
		issuer, err := n.downloadKey(ctx)
		if err != nil {
			return PublicEndpointCreated{}, err
		}
		if open != nil {
			var question [16]byte
			if _, err := io.ReadFull(n.Random, question[:]); err != nil {
				return PublicEndpointCreated{}, err
			}
			if err := open(ctx, downloadkey.Issue(issuer, question, n.now().Add(questionKeyLife))); err != nil {
				return PublicEndpointCreated{}, err
			}
		}
		expires = n.now().Add(ttl)
		id := [16]byte(raw[32:])
		kid := downloadkey.IDText(id)
		download = downloadkey.Issue(issuer, id, expires)
		keyID = &kid
		keyExp = &expires
	}

	var out apigen.Node
	err := n.write(ctx, func(t *tx) error {
		if err := t.freeName(ctx, req.Name, ""); err != nil {
			return err
		}
		before, err := t.ListPublicAddresses(ctx)
		if err != nil {
			return err
		}
		others := map[string]bool{}
		for _, a := range before {
			others[a.NodeID] = true
		}
		if len(others) >= maxGateways {
			return ErrTooManyGateways
		}
		id, err := n.newID()
		if err != nil {
			return err
		}
		if err := t.InsertPublicEndpointNode(ctx, store.InsertPublicEndpointNodeParams{ID: id, TargetName: req.Name}); err != nil {
			return err
		}
		for _, addr := range addrs {
			if err := t.InsertPublicAddress(ctx, store.InsertPublicAddressParams{NodeID: id, Address: addr, Port: nil}); err != nil {
				return err
			}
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
		pv := req.PinnedVersion
		if err := t.PutPublicEndpoint(ctx, store.PutPublicEndpointParams{
			NodeID:          id,
			ManagementPort:  port,
			EnrollTokenHash: tokenHash,
			EnrollExpiresAt: &expires,
			EnrollCreatedBy: &by,
			KeyID:           keyID,
			KeyExpiresAt:    keyExp,
			Outside:         req.Outside,
			PinnedVersion:   &pv,
			ScriptSha256:    scriptSHA,
		}); err != nil {
			return err
		}
		if err := n.rename(ctx, t); err != nil {
			return err
		}
		if err := t.tell(ctx, changeName, id); err != nil {
			return err
		}
		if err := t.tell(ctx, changeInvitation, id); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a public-endpoint node is created", "node", id, "name", req.Name, "managementPort", port, "outside", req.Outside, "pinnedVersion", req.PinnedVersion, "by", by)
		out, err = n.viewOf(ctx, t.Queries, id)
		return err
	})
	if err != nil {
		return PublicEndpointCreated{}, err
	}
	return PublicEndpointCreated{
		Node:            out,
		EnrollToken:     enrollToken,
		EnrollExpiresAt: expires,
		PinnedVersion:   req.PinnedVersion,
		DownloadKey:     download,
	}, nil
}

// PinPublicEndpoint verifies HMAC-SHA256(SHA-256(enrollToken), certDer) against the unexpired
// enrollment token hash, derives certFingerprint = hex(SHA-256(certDer)), pins it on the public
// endpoint, clears enrollment state, and immediately revokes any active download key.
func (n *Nodes) PinPublicEndpoint(ctx context.Context, target, certDerB64, hmacHex, by string) (apigen.Node, error) {
	if certDerB64 == "" {
		return apigen.Node{}, Invalid("certDer is missing")
	}
	certDer, err := base64.StdEncoding.DecodeString(certDerB64)
	if err != nil || len(certDer) == 0 || len(certDer) > maxCertDERBytes {
		return apigen.Node{}, Invalid("certDer must be standard base64 of a DER-encoded X.509 certificate")
	}
	if _, err := x509.ParseCertificate(certDer); err != nil {
		return apigen.Node{}, Invalid("certDer is not a valid X.509 certificate: %v", err)
	}
	if !isLowerHex64(hmacHex) {
		return apigen.Node{}, Invalid("hmac must be 64 lowercase hex characters")
	}
	gotHMAC, err := hex.DecodeString(hmacHex)
	if err != nil || len(gotHMAC) != sha256.Size {
		return apigen.Node{}, Invalid("hmac must be 64 lowercase hex characters")
	}

	var out apigen.Node
	err = n.write(ctx, func(t *tx) error {
		node, err := find(ctx, t.Queries, target)
		if err != nil {
			return err
		}
		if !isPublicEndpoint(node) {
			return ErrNotPublicEndpoint
		}
		pe, err := t.GetPublicEndpoint(ctx, node.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrEnrollmentNotOpen
		}
		if err != nil {
			return err
		}
		now := n.now()
		if pe.CertFingerprint != nil || len(pe.EnrollTokenHash) != sha256.Size || pe.EnrollExpiresAt == nil || !now.Before(*pe.EnrollExpiresAt) {
			return ErrEnrollmentNotOpen
		}
		mac := hmac.New(sha256.New, pe.EnrollTokenHash)
		mac.Write(certDer)
		if !hmac.Equal(mac.Sum(nil), gotHMAC) {
			return ErrHMACMismatch
		}
		sum := sha256.Sum256(certDer)
		fingerprint := hex.EncodeToString(sum[:])
		if err := n.endKey(ctx, t, node.ID, 0); err != nil {
			return err
		}
		if err := t.PinPublicEndpoint(ctx, store.PinPublicEndpointParams{
			NodeID:          node.ID,
			CertFingerprint: &fingerprint,
			PinnedAt:        &now,
		}); err != nil {
			return err
		}
		if err := t.tell(ctx, changeInvitation, node.ID); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a public-endpoint certificate is pinned", "node", node.ID, "target", node.TargetName, "certFingerprint", fingerprint, "by", by)
		out, err = n.viewOf(ctx, t.Queries, node.ID)
		return err
	})
	return out, err
}

// HasActivePublicEndpointVersion reports whether any unexpired, unpinned public-endpoint invitation pins version.
func (n *Nodes) HasActivePublicEndpointVersion(ctx context.Context, version string) (bool, error) {
	return store.New(n.Pool).HasActivePublicEndpointVersion(ctx, store.HasActivePublicEndpointVersionParams{
		PinnedVersion: &version,
		Now:           n.now(),
	})
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
