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
	return closeFor(random, key, struct {
		Secrets       map[string]string              `json:"secrets"`
		RegistryLogin *apigen.ContainerRegistryLogin `json:"registryLogin"`
	}{all(r.Secrets), r.RegistryLogin})
}

func closeFor(random io.Reader, key string, content any) (sealed, error) {
	raw, err := base64.StdEncoding.Strict().DecodeString(key)
	if err != nil || len(raw) != 32 {
		return sealed{}, fmt.Errorf("the node has no key to seal secrets with")
	}
	open, err := json.Marshal(content)
	if err != nil {
		return sealed{}, err
	}
	closed, err := box.SealAnonymous(nil, open, (*[32]byte)(raw), random)
	return sealed{closed, &key}, err
}

// hasSecrets reports whether a request for a service has something that only agents may read.
func hasSecrets(r apigen.ServiceRequest) bool {
	return len(r.Secrets) > 0 || r.RegistryLogin != nil || slices.ContainsFunc(r.SecretFiles, func(f apigen.ServiceSecretFile) bool { return f.Content != "" })
}

// sealService closes the secrets of a request for a service for one of the managers of its swarm.
func sealService(random io.Reader, key string, r apigen.ServiceRequest) (sealed, error) {
	files := map[string]string{}
	for _, f := range r.SecretFiles {
		if f.Content != "" { // else the secret has to be there
			files[f.Secret] = f.Content
		}
	}
	return closeFor(random, key, struct {
		Secrets       map[string]string              `json:"secrets"`
		RegistryLogin *apigen.ContainerRegistryLogin `json:"registryLogin"`
		Files         map[string]string              `json:"files"`
	}{all(r.Secrets), r.RegistryLogin, files})
}

// secretNames are the names of the secret variables, sorted.
func secretNames(secrets map[string]string) []string {
	return append([]string{}, slices.Sorted(maps.Keys(secrets))...)
}

// mark is how a request is known again without its secrets being kept: an HMAC of all of it, with a random key of its own.
// The node and the memory are left out and compared by themselves: neither makes another container. Nor does the login of the
// registry, which is often a token that lasts minutes: it only matters for a pull, and after one that failed any request counts.
func mark(salt []byte, r apigen.ContainerRequest) ([]byte, error) {
	r.Node, r.MemoryMb, r.RegistryLogin = "", 0, nil
	return macOf(salt, r)
}

func macOf(salt []byte, request any) ([]byte, error) {
	raw, err := json.Marshal(request) // the fields have one order, and the keys of maps are sorted
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write(raw)
	return mac.Sum(nil), nil
}

// markService is the same for a service, with the contents of its secret files. The swarm and the node are compared by
// themselves, as both have several names, and so are the replicas, which can be changed alone.
func markService(salt []byte, r apigen.ServiceRequest) ([]byte, error) {
	r.Swarm, r.Node, r.Replicas, r.RegistryLogin = "", "", nil, nil
	return macOf(salt, r)
}

func newMark(random io.Reader, r apigen.ContainerRequest) (salt, sum []byte, err error) {
	if salt, err = newSalt(random); err != nil {
		return nil, nil, err
	}
	sum, err = mark(salt, r)
	return salt, sum, err
}

func newSalt(random io.Reader) ([]byte, error) {
	salt := make([]byte, 32)
	_, err := io.ReadFull(random, salt)
	return salt, err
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
