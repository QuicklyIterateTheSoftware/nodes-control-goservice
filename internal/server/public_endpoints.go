package server

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/programs"
)

//go:embed public_endpoint_install.sh
var publicEndpointInstallScript string

// SigningKeys reads the trusted Ed25519 daemon release-signing public keys from qits-release.
type SigningKeys interface {
	DaemonSigningKeys(ctx context.Context) ([]string, error)
}

var publicIngressFiles = []string{"linux-amd64", "linux-arm64", "linux-amd64.sig", "linux-arm64.sig"}

type publicIngressRelease struct {
	version     string
	sha256AMD64 string
	sha256ARM64 string
}

// latestSignedPublicIngress resolves the newest public-ingress release that has both
// linux-amd64 and linux-arm64 binaries AND both detached .sig files in qits-artifacts.
// Fails closed if any binary or signature is missing.
func (d Deps) latestSignedPublicIngress(ctx context.Context) (publicIngressRelease, error) {
	if d.Programs == nil {
		return publicIngressRelease{}, errors.New("no artifact store configured")
	}
	amd64s, err := d.Programs.List(ctx, "public-ingress-linux-amd64")
	if err != nil {
		return publicIngressRelease{}, fmt.Errorf("public-ingress-linux-amd64: %w", err)
	}
	arm64s, err := d.Programs.List(ctx, "public-ingress-linux-arm64")
	if err != nil {
		return publicIngressRelease{}, fmt.Errorf("public-ingress-linux-arm64: %w", err)
	}
	amd64Sigs, err := d.Programs.List(ctx, "public-ingress-linux-amd64.sig")
	if err != nil {
		return publicIngressRelease{}, fmt.Errorf("public-ingress-linux-amd64.sig: %w", err)
	}
	arm64Sigs, err := d.Programs.List(ctx, "public-ingress-linux-arm64.sig")
	if err != nil {
		return publicIngressRelease{}, fmt.Errorf("public-ingress-linux-arm64.sig: %w", err)
	}
	for _, a := range amd64s {
		armIdx := slices.IndexFunc(arm64s, func(r programs.Release) bool { return r.Version == a.Version })
		if armIdx < 0 {
			continue
		}
		if !slices.ContainsFunc(amd64Sigs, func(r programs.Release) bool { return r.Version == a.Version }) {
			continue
		}
		if !slices.ContainsFunc(arm64Sigs, func(r programs.Release) bool { return r.Version == a.Version }) {
			continue
		}
		return publicIngressRelease{
			version:     a.Version,
			sha256AMD64: a.SHA256,
			sha256ARM64: arm64s[armIdx].SHA256,
		}, nil
	}
	return publicIngressRelease{}, errors.New("no signed public-ingress release has both linux-amd64 and linux-arm64 binaries and signatures")
}

// validateMgmtCAPEM verifies the management CA PEM is non-empty, contains at least one valid X.509
// certificate, and cannot break out of the installer heredoc.
func validateMgmtCAPEM(raw string) (cleaned, caSHA256 string, err error) {
	cleaned = strings.TrimSpace(raw)
	if cleaned == "" {
		return "", "", errors.New("management CA PEM (QITS_TRUST_ANCHORS) is not configured")
	}
	if strings.Contains(cleaned, "QITS_MGMT_CA_EOF") {
		return "", "", errors.New("management CA PEM contains invalid marker")
	}
	rest := []byte(cleaned)
	certs := 0
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return "", "", fmt.Errorf("invalid certificate in management CA PEM: %w", err)
		}
		certs++
	}
	if certs == 0 {
		return "", "", errors.New("management CA PEM contains no certificates")
	}
	// public-ingress install hashes the file written by heredoc (which ends with a trailing newline).
	sum := sha256.Sum256([]byte(cleaned + "\n"))
	return cleaned, hex.EncodeToString(sum[:]), nil
}

func validateSigningKeys(keys []string) (string, error) {
	if len(keys) == 0 {
		return "", errors.New("no daemon release-signing keys available")
	}
	for _, k := range keys {
		dec, err := base64.StdEncoding.Strict().DecodeString(k)
		if err != nil || len(dec) != ed25519.PublicKeySize || len(k) != 44 {
			return "", errors.New("invalid daemon release-signing key")
		}
	}
	return strings.Join(keys, "\n"), nil
}

func renderPublicEndpointInstallScript(rel publicIngressRelease, mgmtCAPEM, caSHA256, signingKeys string) (script, sum string) {
	rendered := strings.NewReplacer(
		"{{VERSION}}", rel.version,
		"{{SHA256_AMD64}}", rel.sha256AMD64,
		"{{SHA256_ARM64}}", rel.sha256ARM64,
		"{{MGMT_CA_SHA256}}", caSHA256,
		"{{MGMT_CA_PEM}}", mgmtCAPEM,
		"{{SIGNING_KEYS}}", signingKeys,
	).Replace(publicEndpointInstallScript)
	raw := sha256.Sum256([]byte(rendered))
	return rendered, hex.EncodeToString(raw[:])
}

func (d Deps) publicEndpointLine(enrollToken, downloadKey, scriptSHA256 string) string {
	scriptURL := d.Outside.scriptURL() + "/" + scriptSHA256
	return `(t=$(mktemp); trap 'rm -f "$t"' EXIT; curl --proto '=https' -fsSL -H 'Qits-Key: ` + downloadKey + `' ` + scriptURL +
		` -o "$t" && printf '%s  %s\n' '` + scriptSHA256 + `' "$t" | sha256sum -c - && sudo env QITS_PUBLIC_ENDPOINT_TOKEN='` + enrollToken +
		`' QITS_PUBLIC_ENDPOINT_KEY='` + downloadKey + `' QITS_PUBLIC_ENDPOINT_FILES='` + d.Outside.Files + `' sh "$t")`
}

func (d Deps) publicEndpointSSHFallback(rel publicIngressRelease, enrollToken, mgmtCAPEM, caSHA256, signingKeys, host string) string {
	return fmt.Sprintf(`# Day-0 / DR workstation SSH fallback (set HOST and ARCH=amd64|arm64):
HOST=%s
ARCH=amd64
VERSION=%s
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
qits artifacts daemon download public-ingress-linux-"$ARCH" "$VERSION" -o "$tmp/public-ingress"
qits artifacts daemon download public-ingress-linux-"$ARCH".sig "$VERSION" -o "$tmp/public-ingress.sig"
cat <<'QITS_MGMT_CA_EOF' > "$tmp/mgmt-client-ca.pem"
%s
QITS_MGMT_CA_EOF
cat <<'QITS_SIGNING_KEYS_EOF' > "$tmp/release-signing.pub"
%s
QITS_SIGNING_KEYS_EOF
scp "$tmp/public-ingress" "$tmp/public-ingress.sig" "$tmp/mgmt-client-ca.pem" "$tmp/release-signing.pub" "$HOST:/tmp/"
ssh "$HOST" "chmod 0755 /tmp/public-ingress && sudo env QITS_PUBLIC_ENDPOINT_TOKEN='%s' /tmp/public-ingress install --mgmt-ca /tmp/mgmt-client-ca.pem --ca-sha256 '%s' --signing-key-file /tmp/release-signing.pub --sig /tmp/public-ingress.sig --version '%s'"`,
		host, rel.version, mgmtCAPEM, signingKeys, enrollToken, caSHA256, rel.version)
}

func (d Deps) CreatePublicEndpoint(ctx context.Context, call apigen.CreatePublicEndpointCall) (apigen.CreatePublicEndpointAnswer, error) {
	body, err := call.Body(maxList)
	if err != nil {
		return refused(unreadable(err), problems[apigen.CreatePublicEndpointAnswer]{400: apigen.CreatePublicEndpoint400})
	}
	outside := true
	if body.Outside != nil {
		outside = *body.Outside
	}
	rel, err := d.latestSignedPublicIngress(ctx)
	if err != nil {
		d.Log.WarnContext(ctx, "no signed public-ingress release is available", "error", err)
		return apigen.CreatePublicEndpoint503(apigen.Problem{
			Code:    "unavailable",
			Message: "no signed public-ingress release is available in qits-artifacts: " + err.Error(),
		}).With("Retry-After", "60"), nil
	}
	mgmtCAPEM, caSHA256, err := validateMgmtCAPEM(d.MgmtCAPEM)
	if err != nil {
		d.Log.WarnContext(ctx, "management CA PEM is unavailable", "error", err)
		return apigen.CreatePublicEndpoint503(apigen.Problem{
			Code:    "unavailable",
			Message: err.Error(),
		}), nil
	}
	if d.SigningKeys == nil {
		return apigen.CreatePublicEndpoint503(apigen.Problem{
			Code:    "unavailable",
			Message: "daemon signing keys client is not configured",
		}), nil
	}
	keys, err := d.SigningKeys.DaemonSigningKeys(ctx)
	if err != nil {
		d.Log.WarnContext(ctx, "daemon signing keys cannot be read from qits-release", "error", err)
		return apigen.CreatePublicEndpoint503(apigen.Problem{
			Code:    "unavailable",
			Message: "daemon signing keys cannot be read from qits-release: " + err.Error(),
		}).With("Retry-After", "60"), nil
	}
	signingKeysText, err := validateSigningKeys(keys)
	if err != nil {
		return apigen.CreatePublicEndpoint503(apigen.Problem{
			Code:    "unavailable",
			Message: err.Error(),
		}), nil
	}

	var script *nodes.JoinScript
	var open func(context.Context, string) error
	if outside {
		rendered, sum := renderPublicEndpointInstallScript(rel, mgmtCAPEM, caSHA256, signingKeysText)
		script = &nodes.JoinScript{SHA256: sum, AgentVersion: "public-ingress:" + rel.version, Script: rendered}
		releaseHold := func() {}
		defer func() { releaseHold() }()
		open = func(ctx context.Context, key string) error {
			if d.Outside.Join == "" {
				return nodes.NotOutside("a public-endpoint outside cannot be invited now: this service has no public address. Set outside=false for the SSH fallback")
			}
			if d.Hold != nil {
				releaseHold = d.Hold()
			}
			return d.Outside.open(ctx, key)
		}
	}

	req := nodes.PublicEndpointCreate{
		Name:          body.Name,
		Addresses:     body.Addresses,
		Outside:       outside,
		PinnedVersion: rel.version,
	}
	if body.ManagementPort != nil {
		req.ManagementPort = *body.ManagementPort
	}
	if body.TTLMinutes != nil {
		req.TTL = time.Duration(*body.TTLMinutes) * time.Minute
	}

	created, err := d.Nodes.CreatePublicEndpoint(ctx, req, by(ctx), script, open)
	if err != nil {
		return refused(err, problems[apigen.CreatePublicEndpointAnswer]{
			400: apigen.CreatePublicEndpoint400,
			409: apigen.CreatePublicEndpoint409,
			503: apigen.CreatePublicEndpoint503,
		})
	}
	out := apigen.PublicEndpointInvitation{
		Node:            created.Node,
		EnrollToken:     created.EnrollToken,
		EnrollExpiresAt: created.EnrollExpiresAt,
		PinnedVersion:   created.PinnedVersion,
	}
	if outside {
		out.Line = d.publicEndpointLine(created.EnrollToken, created.DownloadKey, script.SHA256)
	} else {
		host := body.Addresses[0]
		out.SshFallback = d.publicEndpointSSHFallback(rel, created.EnrollToken, mgmtCAPEM, caSHA256, signingKeysText, host)
	}
	return apigen.CreatePublicEndpoint201(out).With("Cache-Control", "no-store"), nil
}

func (d Deps) PinPublicEndpoint(ctx context.Context, call apigen.PinPublicEndpointCall) (apigen.PinPublicEndpointAnswer, error) {
	body, err := call.Body(maxList)
	var node apigen.Node
	if err != nil {
		err = unreadable(err)
	} else {
		node, err = d.Nodes.PinPublicEndpoint(ctx, call.Node(), body.CertDer, body.Hmac, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PinPublicEndpointAnswer]{
			400: apigen.PinPublicEndpoint400,
			403: apigen.PinPublicEndpoint403,
			404: apigen.PinPublicEndpoint404,
			409: apigen.PinPublicEndpoint409,
		})
	}
	return apigen.PinPublicEndpoint200(node), nil
}

func isPublicIngressPath(path string) bool {
	rest, ok := strings.CutPrefix(path, PublicPrefix+"/public-ingress/")
	if !ok {
		return false
	}
	version, file, ok := strings.Cut(rest, "/")
	return ok && programs.ValidVersion(version) && slices.Contains(publicIngressFiles, file)
}

func (d Deps) getPublicIngressProgram(w http.ResponseWriter, r *http.Request) {
	version, file := r.PathValue("version"), r.PathValue("file")
	if !programs.ValidVersion(version) || !slices.Contains(publicIngressFiles, file) {
		http.NotFound(w, r)
		return
	}
	active, err := d.Nodes.HasActivePublicEndpointVersion(r.Context(), version)
	if err != nil {
		d.Log.ErrorContext(r.Context(), "active public-endpoint versions cannot be checked", "version", version, "error", err)
		w.Header().Set("Retry-After", "60")
		problem(w, http.StatusServiceUnavailable, unavailable)
		return
	}
	if !active {
		http.NotFound(w, r)
		return
	}
	if !d.Limits.download() {
		w.Header().Set("Retry-After", "5")
		problem(w, http.StatusTooManyRequests, apigen.Problem{Code: "rate-limited", Message: "too many downloads, try again"})
		return
	}
	if d.Programs == nil {
		w.Header().Set("Retry-After", "60")
		problem(w, http.StatusServiceUnavailable, unavailable)
		return
	}
	body, length, err := d.Programs.Open(r.Context(), "public-ingress-"+file, version)
	if errors.Is(err, programs.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		d.Log.WarnContext(r.Context(), "public-ingress artifact cannot be read from the store", "version", version, "file", file, "error", err)
		w.Header().Set("Retry-After", "60")
		problem(w, http.StatusServiceUnavailable, unavailable)
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="public-ingress-`+file+`"`)
	if length >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	conn := http.NewResponseController(w)
	if err := conn.SetWriteDeadline(time.Now().Add(downloadTime)); err != nil {
		d.Log.WarnContext(r.Context(), "a download has no time limit", "error", err)
	}
	if _, err := io.Copy(w, body); err == nil && conn.Flush() == nil {
		_ = conn.SetWriteDeadline(time.Time{})
	}
}
