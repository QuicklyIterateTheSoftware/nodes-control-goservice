package containers

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"

	"golang.org/x/crypto/nacl/box"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

// ErrOtherKey is of secrets that were sealed for another key than this machine has: only a new request brings them back.
var ErrOtherKey = errors.New("the secrets were sealed for a key that this machine does not have any more: request the container again")

// Secrets are what a request has and nobody may read again. It shows itself nowhere.
type Secrets struct {
	// Values are environment variables.
	Values map[string]string `json:"secrets"`
	// Login is nil when the image needs none.
	Login *Login `json:"registryLogin"`
}

// ServiceSecrets are those of a swarm service. They show themselves nowhere.
type ServiceSecrets struct {
	Secrets
	// Files are the contents of its Docker secrets, by their names.
	Files map[string]string `json:"files"`
}

// Login is for the registry of the image.
type Login struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

const hidden = "(secret)"

// Format is of fmt.Formatter: no verb shows a value.
func (Secrets) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(hidden)) }

// Format is of fmt.Formatter.
func (Login) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(hidden)) }

// LogValue is of slog.LogValuer: the JSON of a log would have the fields.
func (Secrets) LogValue() slog.Value { return slog.StringValue(hidden) }

// LogValue is of slog.LogValuer.
func (Login) LogValue() slog.Value { return slog.StringValue(hidden) }

// Format is of fmt.Formatter.
func (ServiceSecrets) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(hidden)) }

// LogValue is of slog.LogValuer.
func (ServiceSecrets) LogValue() slog.Value { return slog.StringValue(hidden) }

// sealing is the key pair that secrets for this node are sealed with.
type sealing struct {
	public, private [32]byte
}

// name is the public half, base64.
func (k *sealing) name() string { return base64.StdEncoding.EncodeToString(k.public[:]) }

// loadSealing reads the key in dir, and makes it when there is none. One that cannot be read now is an error: a new one
// would lose the secrets of every container. One that is no key has lost them already.
func loadSealing(dir string, log *slog.Logger) (*sealing, error) {
	path := filepath.Join(dir, "sealing.key")
	raw, err := statefile.Read(path, 1<<10)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	key, bad := ecdh.X25519().NewPrivateKey(raw)
	if bad != nil {
		if err == nil {
			log.Error("the key for secrets is damaged and gets replaced: containers with secrets have to be requested again")
		}
		if key, err = ecdh.X25519().GenerateKey(rand.Reader); err != nil {
			return nil, err
		}
		if err := statefile.Write(path, key.Bytes()); err != nil {
			return nil, err
		}
	}
	return &sealing{public: [32]byte(key.PublicKey().Bytes()), private: [32]byte(key.Bytes())}, nil
}

// open gives the secrets of a container, empty ones when it has none. No error has any part of them.
func (k *sealing) open(c *control.WantedContainer) (Secrets, error) {
	var s Secrets
	if err := k.read(c.Sealed, c.SealedFor, &s); err != nil || c.Sealed == nil {
		return Secrets{}, err
	}
	return s, s.check(c.SecretNames)
}

// openService does the same for a service. What was not sealed for this node is not there, and that is no error.
func (k *sealing) openService(w *control.WantedService) (ServiceSecrets, error) {
	var s ServiceSecrets
	if err := k.read(w.Sealed, w.SealedFor, &s); err != nil || w.Sealed == nil {
		return ServiceSecrets{}, err
	}
	return s, s.check(w.SecretNames)
}

// openLogin opens a box containing only a registryLogin (used for pulling ephemeral terminal images).
func (k *sealing) openLogin(sealed, sealedFor *string) (*Login, error) {
	var boxContent struct {
		RegistryLogin *Login `json:"registryLogin"`
	}
	if err := k.read(sealed, sealedFor, &boxContent); err != nil || sealed == nil {
		return nil, err
	}
	return boxContent.RegistryLogin, nil
}

// openBackupStoreKey opens a box containing the backup store leaf private key PEM.
func (k *sealing) openBackupStoreKey(sealed, sealedFor *string) (string, error) {
	var boxContent struct {
		PrivateKeyPEM string `json:"privateKeyPem"`
	}
	if err := k.read(sealed, sealedFor, &boxContent); err != nil || sealed == nil {
		return "", err
	}
	if boxContent.PrivateKeyPEM == "" {
		return "", errors.New("the backup store private key is missing")
	}
	return boxContent.PrivateKeyPEM, nil
}

// read opens a box into out. Without one it does nothing.
func (k *sealing) read(sealed, sealedFor *string, out any) error {
	if sealed == nil || sealedFor == nil {
		return nil
	}
	if *sealedFor != k.name() {
		return ErrOtherKey
	}
	raw, err := base64.StdEncoding.DecodeString(*sealed)
	if err != nil {
		return errors.New("the secrets are no base64")
	}
	content, ok := box.OpenAnonymous(nil, raw, &k.public, &k.private)
	if !ok {
		return errors.New("the secrets cannot be opened: they are damaged")
	}
	if json.Unmarshal(content, out) != nil {
		return errors.New("the secrets cannot be read")
	}
	return nil
}

// check compares the values with the names that the list has.
func (s Secrets) check(names []string) error {
	for _, name := range names {
		if _, ok := s.Values[name]; !ok {
			return fmt.Errorf("the secret %s is missing", name)
		}
	}
	if len(s.Values) != len(names) { // one without a name in the label would not be blanked later
		return errors.New("there are more secrets than names")
	}
	return nil
}
