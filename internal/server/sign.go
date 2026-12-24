package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"hash"
	"io"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// The headers of an answer to an agent (docs/contract.md, section 4.6).
const (
	signatureHeader = "Answer-Signature"
	keyHeader       = "Nodes-Service-Key"
)

type sentKey struct{}

// signing puts signed around each route.
type signing struct {
	Mux
	d Deps
}

func (s signing) Handle(pattern string, h http.Handler) { s.Mux.Handle(pattern, s.d.signed(h)) }

func text64(sum []byte) string { return base64.RawURLEncoding.EncodeToString(sum) }

func sum64(b []byte) string {
	sum := sha256.Sum256(b)
	return text64(sum[:])
}

// signed signs whatever next answers, a refusal too: its status, its exact bytes and its ETag, for the one request that
// it answers, by the hash of its token, or of its body at a join. No two tokens are alike, and only the agent makes them:
// so no older answer can be shown again, nor that to another node. The private address says the key as well: only there
// is it known who says it.
func (d Deps) signed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := jwt.MapClaims{"iss": d.Nodes.AgentAudience()}
		if token := r.Header.Get("Nodes-Agent-Token"); token != "" {
			claims["req"] = sum64([]byte(token))
		} else {
			raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1)) // a join
			claims["req"] = sum64(raw)
			rest := r.Body
			if err != nil {
				rest = http.NoBody
			}
			r.Body = readCloser{io.MultiReader(bytes.NewReader(raw), rest), r.Body}
		}
		sent := &sentHash{from: r.Body, sum: sha256.New()}
		r.Body = readCloser{sent, r.Body}
		answer := &held{header: w.Header(), status: http.StatusOK}
		next.ServeHTTP(answer, r.WithContext(context.WithValue(r.Context(), sentKey{}, sent)))

		ctx, stop := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
		defer stop()
		// The call as it arrived: somebody between could have made another one of it, to get a refusal.
		claims["method"], claims["path"], claims["sent"] = r.Method, r.URL.Path, sent.text()
		claims["iat"], claims["status"], claims["body"], claims["tag"] = d.Nodes.Now().Unix(), answer.status, sum64(answer.body.Bytes()), w.Header().Get("ETag")
		key, err := d.Nodes.ServiceKey(ctx)
		var signature string
		if err == nil {
			signature, err = jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims).SignedString(key)
		}
		if err != nil { // the database is away: an agent at the public address takes it for no answer
			d.Log.WarnContext(ctx, "an answer to an agent has no signature", "error", err)
		} else {
			w.Header().Set(signatureHeader, signature)
			if !d.public {
				w.Header().Set(keyHeader, text64(key.Public().(ed25519.PublicKey)))
			}
		}
		w.WriteHeader(answer.status)
		_, _ = w.Write(answer.body.Bytes())
	})
}

type readCloser struct {
	io.Reader
	io.Closer
}

// sentHash is the SHA-256 of what is read of a call's body.
type sentHash struct {
	from io.Reader
	sum  hash.Hash
	read bool
}

func (s *sentHash) Read(p []byte) (int, error) {
	n, err := s.from.Read(p)
	s.sum.Write(p[:n])
	s.read = true
	return n, err
}

// text is empty when the body was not looked at: then the answer does not depend on it.
func (s *sentHash) text() string {
	if !s.read {
		return ""
	}
	return text64(s.sum.Sum(nil))
}

// sentBody is the SHA-256 of what was read of the call's body.
func sentBody(ctx context.Context) string {
	if s, ok := ctx.Value(sentKey{}).(*sentHash); ok {
		return s.text()
	}
	return ""
}

// held keeps an answer until it can be signed. The largest is a peer list, of at most 1 MiB.
type held struct {
	header http.Header
	status int
	wrote  bool
	body   bytes.Buffer
}

func (h *held) Header() http.Header { return h.header }

func (h *held) WriteHeader(status int) {
	if !h.wrote {
		h.status, h.wrote = status, true
	}
}

func (h *held) Write(b []byte) (int, error) {
	h.wrote = true
	return h.body.Write(b)
}
