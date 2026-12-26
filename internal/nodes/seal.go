package nodes

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"

	"golang.org/x/crypto/nacl/box"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

// sealed is what a request has of secrets, as it is stored: only the agent of the node can open it. Both box and key are nil
// when there are none.
type sealed struct {
	box []byte
	key *string
}

// seal closes the secrets of a request for the agent with this public key. From here on the service cannot read them.
func seal(random io.Reader, key string, r apigen.ContainerRequest) (sealed, error) {
	if len(r.Secrets) == 0 && r.RegistryLogin == nil {
		return sealed{}, nil
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(key)
	if err != nil || len(raw) != 32 {
		return sealed{}, fmt.Errorf("the node has no key to seal secrets with")
	}
	secrets := r.Secrets
	if secrets == nil {
		secrets = map[string]string{}
	}
	open, err := json.Marshal(struct {
		Secrets       map[string]string              `json:"secrets"`
		RegistryLogin *apigen.ContainerRegistryLogin `json:"registryLogin"`
	}{secrets, r.RegistryLogin})
	if err != nil {
		return sealed{}, err
	}
	closed, err := box.SealAnonymous(nil, open, (*[32]byte)(raw), random)
	return sealed{closed, &key}, err
}

// secretNames are the names of the secret variables, sorted.
func secretNames(r apigen.ContainerRequest) []string {
	return append([]string{}, slices.Sorted(maps.Keys(r.Secrets))...)
}

// mark is how a request is known again without its secrets being kept: an HMAC of all of it, with a random key of its own.
// The node and the memory are left out and compared by themselves: neither makes another container. Nor does the login of the
// registry, which is often a token that lasts minutes: it only matters for a pull, and after one that failed any request counts.
func mark(salt []byte, r apigen.ContainerRequest) ([]byte, error) {
	r.Node, r.MemoryMb, r.RegistryLogin = "", 0, nil
	raw, err := json.Marshal(r) // the fields have one order, and the keys of maps are sorted
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write(raw)
	return mac.Sum(nil), nil
}

func newMark(random io.Reader, r apigen.ContainerRequest) (salt, sum []byte, err error) {
	salt = make([]byte, 32)
	if _, err := io.ReadFull(random, salt); err != nil {
		return nil, nil, err
	}
	sum, err = mark(salt, r)
	return salt, sum, err
}

func sameMark(salt, sum []byte, r apigen.ContainerRequest) (bool, error) {
	other, err := mark(salt, r)
	return err == nil && hmac.Equal(sum, other), err
}

// withoutSecrets is what may be stored of a request in the open.
func withoutSecrets(r apigen.ContainerRequest) ([]byte, error) {
	r.Secrets, r.RegistryLogin, r.Node = nil, nil, ""
	raw, err := json.Marshal(r)
	return bytes.TrimSpace(raw), err
}
