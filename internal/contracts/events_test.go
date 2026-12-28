package contracts_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/bus"
	"qits.wohlben.eu/nodes-control-goservice/internal/certificate"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
)

// told is what the listeners of the events of qits-system and qits-idp did.
type told struct {
	deleted []string
	users   []string
	pokes   int
}

func (n *told) TargetDeleted(_ context.Context, id string) error {
	n.deleted = append(n.deleted, id)
	return nil
}
func (n *told) Poke() { n.pokes++ }
func (n *told) UserDeleted(_ context.Context, id string) error {
	n.users = append(n.users, id)
	return nil
}

// tell hands the event to the listener with that consumer id.
func tell(ctx context.Context, consumer, name string, payload []byte) (*told, error) {
	n := &told{}
	listeners := bus.Listeners(n, "", slog.New(slog.DiscardHandler))
	i := slices.IndexFunc(listeners, func(l eventstream.Listener) bool { return l.ConsumerID == consumer })
	return n, listeners[i].Handle(ctx, nil, eventstream.Frame{Name: name, Payload: string(payload)})
}

// targetDeleted hands the event to its listener, which settles a payload that it cannot read without an error. So
// what counts is the deletion.
func targetDeleted(ctx context.Context, payload []byte) error {
	var event struct{ TargetID string }
	if err := json.Unmarshal(payload, &event); err != nil {
		return err
	}
	n, err := tell(ctx, bus.DeletedConsumerID, bus.TargetDeleted, payload)
	if err != nil {
		return err
	}
	if len(n.deleted) != 1 || n.deleted[0] != event.TargetID {
		return fmt.Errorf("deleted the nodes of %q, not of the target %q", n.deleted, event.TargetID)
	}
	return nil
}

// userDeleted hands the event to its listener. What counts is whose devices go, as with targetDeleted.
func userDeleted(ctx context.Context, payload []byte) error {
	var event struct{ UserID string }
	if err := json.Unmarshal(payload, &event); err != nil {
		return err
	}
	n, err := tell(ctx, bus.UserConsumerID, bus.UserDeleted, payload)
	if err != nil {
		return err
	}
	if len(n.users) != 1 || n.users[0] != event.UserID {
		return fmt.Errorf("removed the devices of %q, not of %q", n.users, event.UserID)
	}
	return nil
}

// targetRenamed hands the event to its listener, which then has the names read again.
func targetRenamed(ctx context.Context, payload []byte) error {
	n, err := tell(ctx, bus.RenamedConsumerID, bus.TargetRenamed, payload)
	if err == nil && n.pokes != 1 {
		err = fmt.Errorf("asked %d times for the names, not once", n.pokes)
	}
	return err
}

// The holder ignores an event that it does not want without an error. So what counts is whether it fetches.

// served is a name of the recorded renewal, the first: with AnyLength the event brings no other.
const served = "example.test"

// certificateIssued is a renewal that covers the served name, which the held certificate does not.
func certificateIssued(t *testing.T) func(context.Context, []byte) error {
	return func(_ context.Context, payload []byte) error {
		if err := fetches(t, tlscert.EventIssued, payload, "1", 60*24*time.Hour, 1); err != nil {
			return fmt.Errorf("a certificate without the name: %w", err)
		}
		// A certificate in its last week is replaced by any other, so only the serial says that this is the held one.
		if err := fetches(t, tlscert.EventIssued, payload, serialOf(payload), 24*time.Hour, 0); err != nil {
			return fmt.Errorf("the certificate of the event itself: %w", err)
		}
		return nil
	}
}

// certificateExpiring is about the certificate that this service still holds.
func certificateExpiring(t *testing.T) func(context.Context, []byte) error {
	return func(_ context.Context, payload []byte) error {
		return fetches(t, tlscert.EventExpiring, payload, serialOf(payload), 60*24*time.Hour, 1)
	}
}

// serialOf is the serial of the event, or another one: then it is the holder that has to miss it.
func serialOf(payload []byte) string {
	var event struct{ Serial string }
	if json.Unmarshal(payload, &event) != nil || event.Serial == "" {
		return "1"
	}
	return event.Serial
}

// fetches gives the event to the listener of a holder whose certificate has the serial and that much time left, and
// fails unless the holder then asks qits-certificates as often as wanted. The bubble has a clock of its own and tells
// when the holder has nothing more to do, so that "not at all" can be seen too. That needs an API without a socket.
func fetches(t *testing.T, name string, payload []byte, serial string, left time.Duration, want int32) (err error) {
	synctest.Test(t, func(t *testing.T) {
		var asked atomic.Int32
		cert, key := selfSigned(t, serial, left)
		holder, wrong := tlscert.New(tlscert.Options{
			URL: "https://certificates.qits.example.test/", CertFile: cert, KeyFile: key,
			ServedHosts: []string{served}, Tokens: token{}, Log: slog.New(slog.DiscardHandler),
			Client: &http.Client{Transport: api(func(r *http.Request) (*http.Response, error) {
				asked.Add(1)
				return &http.Response{StatusCode: http.StatusNotModified, Body: http.NoBody, Request: r}, nil
			})},
		})
		if wrong != nil {
			err = wrong
			return
		}
		go holder.Run(t.Context())
		synctest.Wait()
		if n := asked.Swap(0); n != 1 {
			err = fmt.Errorf("the holder asked %d times at its start", n)
			return
		}
		if err = certificate.Listener(holder).Handle(t.Context(), nil, eventstream.Frame{Name: name, Payload: string(payload)}); err != nil {
			return
		}
		synctest.Wait()
		if n := asked.Load(); n != want {
			err = fmt.Errorf("after %s the holder asked %d times, not %d", name, n, want)
		}
	})
	return err
}

type token struct{}

func (token) Token(context.Context) (string, error) { return "a-token", nil }

type api func(*http.Request) (*http.Response, error)

func (a api) RoundTrip(r *http.Request) (*http.Response, error) { return a(r) }

// selfSigned writes a certificate as the deployer hands it over. It does not cover the served name.
func selfSigned(t *testing.T, serial string, left time.Duration) (certFile, keyFile string) {
	t.Helper()
	number, ok := new(big.Int).SetString(serial, 16)
	if !ok {
		t.Fatalf("the serial %q is not hexadecimal", serial)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: number, DNSNames: []string{"old." + served},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(left),
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, kind string, der []byte) string {
		file := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	return write("tls.crt", "CERTIFICATE", cert), write("tls.key", "PRIVATE KEY", key)
}
