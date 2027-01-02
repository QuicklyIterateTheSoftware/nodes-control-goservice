package server_test

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	"qits.wohlben.eu/nodes-control-goservice/migrations"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

const (
	devicesPath  = "/nodes/api/devices"
	entrancePath = "/nodes/api/device-entrance"
	annID        = "0f6f1a30-0000-4000-8000-00000000000a"
	ann          = "person " + annID
	bob          = "person 0f6f1a30-0000-4000-8000-00000000000b"
)

type dev struct {
	ID, Owner, Name, Client, PublicKey, Address, CreatedBy string
	ClientVersion                                          *string
	ClientVersionUpdatedAt                                 *time.Time
	Managed                                                bool
	CreatedAt                                              time.Time
	LastSeenAt, RemovedAt                                  *time.Time
	RemovedBy, RemovedReason                               *string
}

type door struct {
	Node                                *struct{ Target string }
	Endpoint, PublicKey, SetBy, Problem *string
	Lost                                *struct {
		Node, Reason string
		At           time.Time
	}
}

// theDevice is a request for one. Its key is no node's.
func theDevice(name string, more map[string]any) map[string]any {
	out := map[string]any{"name": name, "publicKey": testkit.Key("device-" + name)}
	for k, v := range more {
		out[k] = v
	}
	return out
}

func addDevice(t *testing.T, e *testkit.Env, caller, name string, more map[string]any) (out dev) {
	t.Helper()
	e.Must(t, caller, "POST", devicesPath, theDevice(name, more), &out)
	return out
}

func devicesOf(t *testing.T, e *testkit.Env, caller, query string) string {
	t.Helper()
	var out struct{ Devices []dev }
	e.Must(t, caller, "GET", devicesPath+query, nil, &out)
	names := []string{}
	for _, d := range out.Devices {
		names = append(names, d.Name)
	}
	return strings.Join(names, " ")
}

// entrance opens it at alpha, which has a public address and shares a network with DNS then.
func entrance(t *testing.T) (e *testkit.Env, alpha, beta *machine) {
	t.Helper()
	e, alpha, beta, _ = sharing(t)
	e.Gateway(t, "alpha")
	putShare(t, e, map[string]any{"dns": "dns:53"})
	e.Must(t, testkit.Admin, "PUT", entrancePath, map[string]any{"node": "alpha"}, nil)
	return e, alpha, beta
}

func TestAPersonHasTheirOwnDevices(t *testing.T) {
	e := testkit.Start(t)
	phone := addDevice(t, e, ann, "phone", map[string]any{"managed": true})
	if phone.Owner != annID || phone.Client != "qits-app" || phone.CreatedBy != annID || phone.Address != "100.99.0.1" || !phone.Managed || phone.LastSeenAt != nil || phone.RemovedAt != nil {
		t.Errorf("%+v", phone)
	}
	if other := addDevice(t, e, bob, "phone", map[string]any{"publicKey": testkit.Key("bobs")}); other.Address != "100.99.0.2" || other.Managed || other.Client != "wireguard" {
		t.Errorf("%+v", other)
	}
	// An app that lost the answer asks again. The name and client are those of the first time.
	status, _, body := e.Call(t, ann, "POST", devicesPath, map[string]any{"name": "other", "client": "other-app", "publicKey": phone.PublicKey})
	var again dev
	if err := json.Unmarshal(body, &again); status != 200 || err != nil || again.ID != phone.ID || again.Name != "phone" || again.Client != "qits-app" {
		t.Errorf("%d %s", status, body)
	}

	one := devicesPath + "/" + phone.ID
	for caller, want := range map[string]string{ann: "phone", bob: "phone", testkit.Admin: "phone phone", "qits:admin-agent": "phone phone", "qits:desk-admin": "phone phone", testkit.QitsIdp: "phone phone"} {
		if got := devicesOf(t, e, caller, ""); got != want {
			t.Errorf("%s sees %q", caller, got)
		}
	}
	for _, caller := range []string{ann, testkit.Admin, "qits:admin-agent", "qits:desk-admin", testkit.QitsIdp} {
		var got dev
		e.Must(t, caller, "GET", one, nil, &got)
		if got.ID != phone.ID {
			t.Errorf("%s read %+v", caller, got)
		}
	}
	if got := devicesOf(t, e, testkit.Admin, "?owner="+strings.ToUpper(annID)) + "|" + devicesOf(t, e, testkit.Admin, "?owner=me") + "|" + devicesOf(t, e, bob, "?owner="+annID) + "|" + devicesOf(t, e, ann, "?owner=me"); got != "phone|||phone" {
		t.Errorf("by owner: %s", got)
	}
	// What belongs to somebody else is not there.
	e.Refused(t, 404, "unknown-device", bob, "GET", one, nil)
	e.Refused(t, 404, "unknown-device", bob, "DELETE", one, nil)
	e.Refused(t, 404, "unknown-device", bob, "GET", one+"/connection", nil)
	e.Refused(t, 403, "owner-refused", bob, "POST", devicesPath, theDevice("mine", map[string]any{"owner": annID}))
	e.Refused(t, 409, "key-in-use", bob, "POST", devicesPath, theDevice("phone", nil))
	// Who is neither a person, an admin, nor the idp has none and sees none.
	forAnn := theDevice("tablet", map[string]any{"owner": annID})
	for _, caller := range []string{"qits:agent", "qits:desk", "qits:system", "dev-qits-ci", "dev-qits-idp", "prod-qits-idp-goservice", "acting " + testkit.QitsIdp} {
		e.Refused(t, 403, "people-only", caller, "GET", devicesPath, nil)
		e.Refused(t, 403, "people-only", caller, "POST", devicesPath, theDevice("agents", nil))
		e.Refused(t, 403, "people-only", caller, "POST", devicesPath, forAnn)
		e.Refused(t, 403, "people-only", caller, "POST", devicesPath, theDevice("own", map[string]any{"owner": caller}))
		e.Refused(t, 403, "people-only", caller, "GET", one, nil)
		e.Refused(t, 403, "people-only", caller, "DELETE", one, nil)
		e.Refused(t, 403, "people-only", caller, "GET", one+"/connection", nil)
	}
	for _, path := range []string{devicesPath, one, one + "/connection", entrancePath} {
		if status, _, _ := e.Call(t, "", "GET", path, nil); status != 401 {
			t.Errorf("%s without a sign-in: %d", path, status)
		}
	}

	// Only the idp adds for others, and has to say for whom. An admin is the owner of what they add.
	for _, caller := range []string{testkit.Admin, "qits:admin-agent", "qits:desk-admin"} {
		e.Refused(t, 403, "owner-refused", caller, "POST", devicesPath, forAnn)
	}
	tablet := addDevice(t, e, testkit.QitsIdp, "tablet", map[string]any{"owner": strings.ToUpper(annID)})
	if tablet.Owner != annID || tablet.CreatedBy != testkit.QitsIdp {
		t.Errorf("%+v", tablet)
	}
	if d := addDevice(t, e, "qits:admin-agent", "box", nil); d.Owner != "a-qits:admin-agent" {
		t.Errorf("%+v", d)
	}
	e.Refused(t, 400, "invalid-request", testkit.QitsIdp, "POST", devicesPath, theDevice("new", nil))
	e.Refused(t, 400, "invalid-request", testkit.QitsIdp, "POST", devicesPath, theDevice("own", map[string]any{"owner": testkit.QitsIdp}))
	e.Must(t, ann, "DELETE", one, nil, nil)
	if got := devicesOf(t, e, ann, "") + "|" + devicesOf(t, e, ann, "?removed=true"); got != "tablet|phone tablet" {
		t.Error(got)
	}
	var byIdp dev
	e.Must(t, testkit.QitsIdp, "DELETE", devicesPath+"/"+tablet.ID, nil, &byIdp)
	if byIdp.RemovedAt == nil || *byIdp.RemovedReason != "removed" || *byIdp.RemovedBy != testkit.QitsIdp {
		t.Errorf("%+v", byIdp)
	}
	for i, caller := range []string{testkit.Admin, "qits:admin-agent", "qits:desk-admin"} {
		var left dev
		e.Must(t, caller, "DELETE", devicesPath+"/"+addDevice(t, e, bob, fmt.Sprintf("laptop-%d", i), nil).ID, nil, &left)
		if left.RemovedAt == nil || *left.RemovedReason != "removed" || *left.RemovedBy == left.Owner {
			t.Errorf("%s: %+v", caller, left)
		}
	}
}

func TestDevicesThatAreRefused(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	e.Join(t, "alpha", "alpha")
	phone := addDevice(t, e, ann, "phone", nil)
	for what, c := range map[string]struct {
		status int
		code   string
		body   any
	}{
		"no body":            {400, "invalid-request", "{"},
		"a bad name":         {400, "invalid-request", theDevice("a", map[string]any{"name": "My Phone"})},
		"a bad client":       {400, "invalid-request", theDevice("a", map[string]any{"client": "My Client"})},
		"client leading -":   {400, "invalid-request", theDevice("a", map[string]any{"client": "-wireguard"})},
		"client trailing -":  {400, "invalid-request", theDevice("a", map[string]any{"client": "wireguard-"})},
		"client too long":    {400, "invalid-request", theDevice("a", map[string]any{"client": strings.Repeat("a", 64)})},
		"no key":             {400, "invalid-request", theDevice("a", map[string]any{"publicKey": "abc"})},
		"a bad id":           {400, "invalid-request", theDevice("a", map[string]any{"id": "7"})},
		"a bad owner":        {400, "invalid-request", theDevice("a", map[string]any{"owner": "a b"})},
		"the name again":     {409, "name-taken", theDevice("phone", map[string]any{"publicKey": testkit.Key("second"), "owner": annID})},
		"the key, other id":  {409, "key-in-use", theDevice("phone", map[string]any{"owner": annID, "id": testkit.ID(90)})},
		"the id of a device": {409, "id-in-use", theDevice("a", map[string]any{"id": phone.ID})},
		"the id of a node":   {409, "id-in-use", theDevice("a", map[string]any{"id": testkit.ID(1)})},
		"the key of a node":  {409, "key-in-use", theDevice("a", map[string]any{"publicKey": testkit.Key("alpha")})},
	} {
		t.Run(what, func(t *testing.T) { e.Refused(t, c.status, c.code, ann, "POST", devicesPath, c.body) })
	}
	e.Refused(t, 409, "key-in-use", testkit.QitsIdp, "POST", devicesPath, theDevice("phone", map[string]any{"owner": "somebody"}))
	e.Refused(t, 400, "invalid-request", ann, "GET", devicesPath+"?removed=perhaps", nil)
	e.Refused(t, 404, "unknown-device", ann, "GET", devicesPath+"/phone", nil)
	e.Refused(t, 404, "unknown-device", testkit.Admin, "DELETE", devicesPath+"/"+testkit.ID(1), nil)
	if got := devicesOf(t, e, testkit.Admin, "?removed=true"); got != "phone" {
		t.Error(got)
	}
	// A private key that somebody sends all the same goes nowhere.
	const secret = "aGVyZS1pcy1hLXByaXZhdGUta2V5LW9mLWEtZGV2aWM="
	addDevice(t, e, bob, "chatty", map[string]any{"privateKey": secret})
	_, _, all := e.Call(t, testkit.Admin, "GET", devicesPath, nil)
	rows, err := e.Pool.Query(t.Context(), "SELECT 1 FROM device d WHERE d::text LIKE '%' || $1 || '%'", secret)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() || strings.Contains(string(all), secret) {
		t.Error("the private key is kept")
	}
	// One from the network before keeps its id.
	if d := addDevice(t, e, ann, "old", map[string]any{"id": testkit.ID(77)}); d.ID != testkit.ID(77) {
		t.Errorf("%+v", d)
	}
}

func TestARemovedKeyNeverGetsInAgain(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	first := addDevice(t, e, ann, "phone", nil)
	addDevice(t, e, ann, "tablet", nil)
	var gone, again dev
	e.Must(t, ann, "DELETE", devicesPath+"/"+first.ID, nil, &gone)
	e.Clock.Add(time.Hour)
	e.Must(t, testkit.Admin, "DELETE", devicesPath+"/"+first.ID, nil, &again)
	if !again.RemovedAt.Equal(*gone.RemovedAt) || *again.RemovedBy != annID {
		t.Errorf("removed twice: %+v", again)
	}
	for _, caller := range []string{ann, bob, testkit.Admin} {
		e.Refused(t, 409, "key-removed", caller, "POST", devicesPath, theDevice("phone", nil))
	}
	e.Refused(t, 409, "key-removed", ann, "POST", devicesPath, theDevice("phone", map[string]any{"id": first.ID}))
	e.Refused(t, 409, "id-in-use", ann, "POST", devicesPath, theDevice("phone", map[string]any{"id": first.ID, "publicKey": testkit.Key("new")}))
	e.Refused(t, 409, "device-removed", ann, "GET", devicesPath+"/"+first.ID+"/connection", nil)
	// Its name and address are free, its key is that of no node either.
	if d := addDevice(t, e, ann, "phone", map[string]any{"publicKey": testkit.Key("new")}); d.Address != first.Address || d.ID == first.ID {
		t.Errorf("%+v", d)
	}
	for _, key := range []string{"device-phone", "device-tablet"} {
		status, _, body := e.Call(t, "", "POST", "/join", testkit.JoinBody(e.Token(t, "alpha"), key))
		if status != 409 || !strings.Contains(string(body), "key-in-use") {
			t.Errorf("a node joins with the key of a device: %d %s", status, body)
		}
	}
}

// The lists of nodes, names, versions, subnets and swarms, and the agents' own, are the same bytes with a device as without one.
func TestADeviceIsNoNode(t *testing.T) {
	e, alpha, beta, _ := sharing(t)
	look := func() map[string]string {
		out := map[string]string{}
		for _, path := range []string{"nodes", "names", "resources", "pins", "subnets", "shares", "swarms", "nodes/alpha", "nodes/alpha/paths", "suggestions", "direct-connections", "containers", "services"} {
			_, _, body := e.Call(t, testkit.Admin, "GET", "/nodes/api/"+path, nil)
			out[path] = string(body)
		}
		_, out["the list of alpha"] = alpha.peers(t)
		_, out["the list of beta"] = beta.peers(t)
		return out
	}
	before := look()
	d := addDevice(t, e, ann, "phone", nil)
	for path, body := range look() {
		if body != before[path] {
			t.Errorf("%s has the device: %s", path, body)
		}
	}
	for _, asked := range []string{d.ID, d.Name} {
		e.Refused(t, 404, "unknown-node", testkit.Admin, "GET", "/nodes/api/nodes/"+asked, nil)
	}
	if status, _, body := e.Call(t, "dev-qits-ci", "POST", "/nodes/api/containers", map[string]any{"image": "registry.example.test/a@sha256:" + strings.Repeat("a", 64), "node": d.Name}); status < 400 || status >= 500 {
		t.Errorf("a container on a device: %d %s", status, body)
	}
}

func TestTheEntranceIsOffByDefault(t *testing.T) {
	e, alpha, _, _ := sharing(t)
	d := addDevice(t, e, ann, "phone", nil)
	var got door
	e.Must(t, ann, "GET", entrancePath, nil, &got)
	if got != (door{}) {
		t.Errorf("%+v", got)
	}
	e.Refused(t, 409, "no-entrance", ann, "GET", devicesPath+"/"+d.ID+"/connection", nil)
	for _, caller := range []string{ann, "qits:agent", "qits:desk"} {
		for _, method := range []string{"PUT", "DELETE"} {
			if status, _, _ := e.Call(t, caller, method, entrancePath, map[string]any{"node": "alpha"}); status != 403 {
				t.Errorf("%s by %s: %d", method, caller, status)
			}
		}
	}

	set := func(node string) map[string]any { return map[string]any{"node": node} }
	e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", entrancePath, set(""))
	e.Refused(t, 404, "unknown-node", testkit.Admin, "PUT", entrancePath, set("nowhere"))
	e.Sync(t, "alpha", "beta", "gamma", "delta")
	e.Refused(t, 409, "not-joined", testkit.Admin, "PUT", entrancePath, set("delta"))
	e.Refused(t, 409, "no-public-address", testkit.Admin, "PUT", entrancePath, set("alpha"))
	e.Gateway(t, "alpha")
	e.Refused(t, 409, "no-shared-dns", testkit.Admin, "PUT", entrancePath, set("alpha"))
	putShare(t, e, nil)
	e.Refused(t, 409, "no-shared-dns", testkit.Admin, "PUT", entrancePath, set("alpha"))
	if _, raw := alpha.peers(t); strings.Contains(raw, "devices") {
		t.Errorf("the agent hears of devices: %s", raw)
	}
	putShare(t, e, map[string]any{"dns": "dns:53"})
	e.Must(t, testkit.Admin, "PUT", entrancePath, set("alpha"), &got)
	if got.Node == nil || got.Node.Target != "alpha" || got.Problem != nil || got.Lost != nil || got.Endpoint == nil || !strings.HasPrefix(*got.Endpoint, "public.alpha.nodes.") {
		t.Errorf("%+v", got)
	}
}

func TestTheConfigOfADevice(t *testing.T) {
	e, _, _ := entrance(t)
	d := addDevice(t, e, ann, "phone", nil)
	var out struct {
		Device, Address, AddressRange, Dns, Domain, PublicKey, Endpoint, Config string
		Mtu                                                                     int
		AllowedIps                                                              []string
	}
	e.Must(t, ann, "GET", devicesPath+"/"+d.ID+"/connection", nil, &out)
	if out.Device != d.ID || out.Address != d.Address || out.AddressRange != "100.99.0.0/24" || out.Dns != "10.231.0.1" || out.PublicKey != testkit.Key("alpha") || out.Mtu != 1280 || out.Domain == "" {
		t.Errorf("%+v", out)
	}
	want := fmt.Sprintf(`# phone/wireguard (%s)
[Interface]
PrivateKey = <PRIVATE_KEY>
Address = 100.99.0.1/32
DNS = 10.231.0.1
MTU = 1280

[Peer]
PublicKey = %s
Endpoint = public.alpha.nodes.%s:27812
AllowedIPs = 10.231.0.0/16
`, d.ID, testkit.Key("alpha"), out.Domain)
	if out.Config != want {
		t.Errorf("%s\nwant\n%s", out.Config, want)
	}
	for _, caller := range []string{testkit.Admin, "qits:admin-agent", "qits:desk-admin", testkit.QitsIdp} {
		var conn struct{ Device string }
		e.Must(t, caller, "GET", devicesPath+"/"+d.ID+"/connection", nil, &conn)
		if conn.Device != d.ID {
			t.Errorf("%s: %+v", caller, conn)
		}
	}
	e.Refused(t, 404, "unknown-device", bob, "GET", devicesPath+"/"+d.ID+"/connection", nil)
	e.Refused(t, 403, "people-only", "dev-qits-ci", "GET", devicesPath+"/"+d.ID+"/connection", nil)
}

func TestOnlyTheEntranceHasTheDevices(t *testing.T) {
	e, alpha, beta := entrance(t)
	list := func(m *machine) string {
		var out struct{ Self struct{ Devices []any } }
		_, raw := m.peers(t)
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		got, _ := json.Marshal(out.Self.Devices)
		return string(got)
	}
	d := addDevice(t, e, ann, "phone", nil)
	if got, want := list(alpha), fmt.Sprintf(`[{"address":"100.99.0.1","id":"%s","publicKey":"%s"}]`, d.ID, d.PublicKey); got != want {
		t.Errorf("%s, want %s", got, want)
	}
	if got := list(beta); got != "null" {
		t.Errorf("beta has %s", got)
	}

	// The agent waits for its list: a removal must reach it at once.
	_, header, _ := alpha.Call(t, "", "GET", "/nodes/api/agent/peers", nil, alpha.headers(t)...)
	headers := alpha.headers(t, "If-None-Match", header.Get("ETag"), "Prefer", "wait=20")
	got := make(chan int, 1)
	go func() {
		status, _, _ := alpha.Call(t, "", "GET", "/nodes/api/agent/peers", nil, headers...)
		got <- status
	}()
	time.Sleep(100 * time.Millisecond)
	e.Must(t, ann, "DELETE", devicesPath+"/"+d.ID, nil, nil)
	select {
	case status := <-got:
		if status != 200 || list(alpha) != "null" {
			t.Error(status, list(alpha))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the agent still waits")
	}

	addDevice(t, e, ann, "tablet", nil)
	if list(alpha) == "null" {
		t.Error("the new device is not in the list")
	}
	e.Must(t, testkit.Admin, "DELETE", entrancePath, nil, nil)
	e.Must(t, testkit.Admin, "DELETE", entrancePath, nil, nil)
	if got := list(alpha); got != "null" {
		t.Errorf("the entrance is off, and the agent has %s", got)
	}
	if devicesOf(t, e, ann, "") != "tablet" {
		t.Error("the device is gone with the entrance")
	}
}

func TestTheEntranceKeepsWhatItNeeds(t *testing.T) {
	e, _, _ := entrance(t)
	e.Gateway(t, "beta")
	e.Refused(t, 409, "entrance-elsewhere", testkit.Admin, "PUT", entrancePath, map[string]any{"node": "beta"})
	e.Refused(t, 409, "share-in-use", testkit.Admin, "DELETE", sharePath("alpha"), nil)
	e.Refused(t, 409, "share-in-use", testkit.Admin, "PUT", sharePath("alpha"), apps(nil))

	// A public address can go at any time: then it says why nobody connects.
	d := addDevice(t, e, ann, "phone", nil)
	e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/alpha/public-addresses", map[string]any{"addresses": []any{}}, nil)
	var got door
	e.Must(t, ann, "GET", entrancePath, nil, &got)
	if got.Node == nil || got.Problem == nil || got.Endpoint != nil {
		t.Errorf("%+v", got)
	}
	e.Refused(t, 409, "no-entrance", ann, "GET", devicesPath+"/"+d.ID+"/connection", nil)

	e.Must(t, testkit.Admin, "DELETE", entrancePath, nil, nil)
	e.Must(t, testkit.Admin, "DELETE", sharePath("alpha"), nil, nil)
}

func TestTheEntranceSaysWhoItSaw(t *testing.T) {
	e, alpha, beta := entrance(t)
	d := addDevice(t, e, ann, "phone", nil)
	seen := func() string {
		var out dev
		e.Must(t, ann, "GET", devicesPath+"/"+d.ID, nil, &out)
		if out.LastSeenAt == nil {
			return "never"
		}
		return out.LastSeenAt.UTC().Format(time.RFC3339)
	}
	now := e.Clock.Now().UTC().Truncate(time.Second)
	says := func(at time.Time, id string) map[string]any {
		return map[string]any{"devices": []any{map[string]any{"id": id, "seenAt": at}}}
	}
	beta.tells(t, says(now, d.ID))
	if got := seen(); got != "never" {
		t.Errorf("beta is not the entrance, and set %s", got)
	}
	alpha.tells(t, says(now, d.ID))
	alpha.tells(t, says(now.Add(-time.Hour), d.ID))
	alpha.tells(t, says(now, testkit.ID(99)))
	alpha.tells(t, nil)
	if got := seen(); got != now.Format(time.RFC3339) {
		t.Errorf("%s, not %s", got, now)
	}
	e.Quiet(t)
	alpha.tells(t, says(now.Add(time.Second), d.ID))
	if got := told(t, e); len(got) != 0 {
		t.Errorf("each handshake is told: %v", got)
	}
}

func TestARemovalIsTold(t *testing.T) {
	e := testkit.Start(t)
	phone, tablet := addDevice(t, e, ann, "phone", nil), addDevice(t, e, ann, "tablet", nil)
	other := addDevice(t, e, bob, "laptop", nil)
	removals := func() string {
		out := []string{}
		for _, event := range e.Events.Take("DeviceRemoved") {
			raw, err := json.Marshal(event.Payload)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, string(raw))
		}
		return strings.Join(out, "\n")
	}
	payload := func(d dev, reason string) string {
		return fmt.Sprintf(`{"deviceId":"%s","owner":"%s","name":"%s","client":"%s","publicKey":"%s","address":"%s","reason":"%s"}`, d.ID, d.Owner, d.Name, d.Client, d.PublicKey, d.Address, reason)
	}
	e.Must(t, ann, "DELETE", devicesPath+"/"+phone.ID, nil, nil)
	e.Must(t, ann, "DELETE", devicesPath+"/"+phone.ID, nil, nil)
	if got := removals(); got != payload(phone, "removed") {
		t.Error(got)
	}
	// The removal holds although nobody can be told, and is told later, once.
	e.Events.Fail(errors.New("no stream"))
	if err := e.Nodes.UserDeleted(t.Context(), annID); err != nil {
		t.Fatal(err)
	}
	if err := e.Nodes.TellRemovals(t.Context()); err == nil {
		t.Error("the removal counts as told")
	}
	e.Events.Fail(nil)
	for range 2 {
		if err := e.Nodes.TellRemovals(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := removals(); got != payload(tablet, "user-deleted") {
		t.Error(got)
	}
	if got := devicesOf(t, e, testkit.Admin, ""); got != other.Name {
		t.Errorf("left: %s", got)
	}
}

func TestAnOwnerHasTwentyDevicesAtMost(t *testing.T) {
	e := testkit.Start(t)
	var first dev
	for n := range 20 {
		caller, more := ann, map[string]any(nil)
		if n%2 == 1 { // what the idp adds for them counts for them
			caller, more = testkit.QitsIdp, map[string]any{"owner": annID}
		}
		if d := addDevice(t, e, caller, fmt.Sprintf("d%d", n), more); n == 0 {
			first = d
		}
	}
	e.Refused(t, 409, "too-many-devices", ann, "POST", devicesPath, theDevice("more", nil))
	e.Refused(t, 409, "too-many-devices", testkit.QitsIdp, "POST", devicesPath, theDevice("more", map[string]any{"owner": annID}))
	addDevice(t, e, ann, "d0", nil) // one that is there already
	addDevice(t, e, bob, "bobs", nil)
	e.Must(t, ann, "DELETE", devicesPath+"/"+first.ID, nil, nil)
	addDevice(t, e, ann, "more", nil)

	for n := range 20 {
		addDevice(t, e, testkit.Admin, fmt.Sprintf("a%d", n), nil)
	}
	e.Refused(t, 409, "too-many-devices", testkit.Admin, "POST", devicesPath, theDevice("a20", nil))
}

func TestTheNetworkOfDevicesIsFull(t *testing.T) {
	e := testkit.Start(t)
	e.Exec(t, `INSERT INTO device (id, owner, name, public_key, address, managed, created_at, created_by)
		SELECT gen_random_uuid(), 'somebody', 'd' || n, 'key' || n, '100.99.0.0'::inet + n, false, now(), 'test' FROM generate_series(1, 254) n`)
	e.Refused(t, 503, "network-full", ann, "POST", devicesPath, theDevice("one-more", nil))
}

// Somebody's sign-in lives on for some minutes after they were deleted.
func TestADeletedPersonGetsNoDevice(t *testing.T) {
	e := testkit.Start(t)
	addDevice(t, e, ann, "phone", nil)
	for range 2 { // the event can come again
		if err := e.Nodes.UserDeleted(t.Context(), annID); err != nil {
			t.Fatal(err)
		}
	}
	e.Refused(t, 409, "owner-deleted", ann, "POST", devicesPath, theDevice("tablet", nil))
	for _, owner := range []string{annID, strings.ToUpper(annID), "urn:uuid:" + annID} {
		e.Refused(t, 409, "owner-deleted", testkit.QitsIdp, "POST", devicesPath, theDevice("tablet", map[string]any{"owner": owner}))
	}
	if got := devicesOf(t, e, testkit.Admin, ""); got != "" {
		t.Errorf("left: %s", got)
	}
	addDevice(t, e, bob, "laptop", nil)
}

func TestKeysThatNoDeviceMakes(t *testing.T) {
	e := testkit.Start(t)
	phone := addDevice(t, e, ann, "phone", nil)
	e.Must(t, ann, "DELETE", devicesPath+"/"+phone.ID, nil, nil)
	twin, err := base64.StdEncoding.DecodeString(phone.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	twin[31] |= 0x80
	refused := map[string][]byte{"the removed key with its top bit set": twin}
	// The points of small order: the shared secret with each is known to everybody.
	for _, weak := range []string{
		"0000000000000000000000000000000000000000000000000000000000000000",
		"0100000000000000000000000000000000000000000000000000000000000000",
		"e0eb7a7c3b41b8ae1656e3faf19fc46ada098deb9c32b1fd866205165f49b800",
		"5f9c95bca3508c24b1d0b1559c83ef5b04445cc4581c8e86d8224eddd09f1157",
		"ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
		"edffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
		"eeffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
		"f6ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f", // 9 in another spelling
	} {
		if refused[weak], err = hex.DecodeString(weak); err != nil {
			t.Fatal(err)
		}
	}
	for what, key := range refused {
		t.Run(what, func(t *testing.T) {
			e.Refused(t, 400, "invalid-request", ann, "POST", devicesPath, theDevice("a", map[string]any{"publicKey": base64.StdEncoding.EncodeToString(key)}))
		})
	}
}

// Rows stay for ever, so adding and removing has a bound too.
func TestDevicesAreNotAddedWithoutEnd(t *testing.T) {
	e := testkit.Start(t)
	add := func(n int) dev { return addDevice(t, e, ann, fmt.Sprintf("d%d", n), nil) }
	first := add(0)
	e.Must(t, ann, "DELETE", devicesPath+"/"+first.ID, nil, nil)
	for n := 1; n < 40; n++ {
		e.Must(t, ann, "DELETE", devicesPath+"/"+add(n).ID, nil, nil)
	}
	e.Refused(t, 429, "too-many-additions", ann, "POST", devicesPath, theDevice("more", nil))
	e.Refused(t, 429, "too-many-additions", testkit.QitsIdp, "POST", devicesPath, theDevice("more", map[string]any{"owner": annID}))
	addDevice(t, e, bob, "laptop", nil)
	e.Clock.Add(time.Hour + time.Second)
	addDevice(t, e, ann, "more", nil)
	e.Refused(t, 409, "key-removed", ann, "POST", devicesPath, theDevice("d0", nil))
}

func TestMeIsTheCaller(t *testing.T) {
	e := testkit.Start(t)
	if d := addDevice(t, e, ann, "phone", map[string]any{"owner": "me"}); d.Owner != annID {
		t.Errorf("%+v", d)
	}
	mine, named := addDevice(t, e, testkit.Admin, "a", nil), addDevice(t, e, testkit.Admin, "b", map[string]any{"owner": "me"})
	if named.Owner != mine.Owner || named.Owner == "me" {
		t.Errorf("%+v", named)
	}
	if got := devicesOf(t, e, testkit.Admin, "?owner=me"); got != "a b" {
		t.Error(got)
	}
}

func TestAReportWithAnOddIDIsRefused(t *testing.T) {
	e, alpha, _ := entrance(t)
	d := addDevice(t, e, ann, "phone", nil)
	for _, id := range []string{"urn:uuid:" + d.ID, "{" + d.ID + "}", strings.ReplaceAll(d.ID, "-", ""), "7", ""} {
		report := testkit.ReportBody(27812, nil)
		report["devices"] = []any{map[string]any{"id": id, "seenAt": e.Clock.Now()}}
		status, _, body := e.Call(t, "", "PUT", "/nodes/api/agent/report", report, alpha.headers(t)...)
		if status != 400 || !strings.Contains(string(body), "invalid-request") {
			t.Errorf("%q: %d %s", id, status, body)
		}
	}
}

// The configs of the devices have the key of the machine that was the entrance: another one in its place is not it without a word.
func TestTheEntranceEndsWithItsMachine(t *testing.T) {
	for what, c := range map[string]struct {
		says, reason string
		do           func(t *testing.T, e *testkit.Env)
	}{
		"removed": {"alpha was removed", "removed", func(t *testing.T, e *testkit.Env) {
			e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha", nil, nil)
		}},
		"removed, back as new": {"alpha was removed", "removed", func(t *testing.T, e *testkit.Env) {
			e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha", nil, nil)
			e.Join(t, "alpha", "new")
		}},
		"joined with new keys": {"alpha joined again with new keys", "new-keys", func(t *testing.T, e *testkit.Env) { e.Join(t, "alpha", "new") }},
	} {
		t.Run(what, func(t *testing.T) {
			e, _, _ := entrance(t)
			d := addDevice(t, e, ann, "phone", nil)
			at := e.Clock.Now()
			c.do(t, e)
			var got door
			e.Must(t, ann, "GET", entrancePath, nil, &got)
			if got.Node != nil || got.PublicKey != nil || got.Problem == nil || !strings.Contains(*got.Problem, c.says) {
				t.Fatalf("%+v", got)
			}
			if got.Lost == nil || got.Lost.Node != "alpha" || got.Lost.Reason != c.reason || !got.Lost.At.Equal(at) {
				t.Fatalf("lost = %+v", got.Lost)
			}
			_, _, body := e.Call(t, ann, "GET", devicesPath+"/"+d.ID+"/connection", nil)
			if !strings.Contains(string(body), "no-entrance") || !strings.Contains(string(body), c.says) {
				t.Errorf("%s", body)
			}
			e.Must(t, testkit.Admin, "DELETE", entrancePath, nil, nil)
			got = door{}
			if e.Must(t, ann, "GET", entrancePath, nil, &got); got.Problem != nil || got.Lost != nil {
				t.Errorf("switched off by an admin: problem=%v lost=%+v", got.Problem, got.Lost)
			}
		})
	}
	t.Run("deleted row from before nodes-143", func(t *testing.T) {
		e := testkit.Start(t)
		at := e.Clock.Now().UTC().Truncate(time.Second)
		e.Exec(t, `INSERT INTO device_entrance_lost (one, target, reason, at) VALUES (true, 'alpha', 'deleted', $1)`, at)
		var got door
		e.Must(t, ann, "GET", entrancePath, nil, &got)
		if got.Node != nil || got.Problem == nil || !strings.Contains(*got.Problem, "alpha was deleted") {
			t.Fatalf("%+v", got)
		}
		if got.Lost == nil || got.Lost.Node != "alpha" || got.Lost.Reason != "deleted" || !got.Lost.At.Equal(at) {
			t.Fatalf("lost = %+v", got.Lost)
		}
	})
	t.Run("it is not deleted meanwhile", func(t *testing.T) {
		e, _, _ := entrance(t)
		e.Refused(t, 409, "share-in-use", testkit.Admin, "DELETE", "/nodes/api/nodes/alpha/entry?leaveBehind=true", nil)
	})
	t.Run("the same machine joins again", func(t *testing.T) {
		e, _, _ := entrance(t)
		e.Join(t, "alpha", "alpha")
		var got door
		if e.Must(t, ann, "GET", entrancePath, nil, &got); got.Node == nil || got.Lost != nil {
			t.Errorf("the entrance is off: %+v", got)
		}
	})
	t.Run("set again", func(t *testing.T) {
		e, _, _ := entrance(t)
		e.Join(t, "alpha", "new")
		e.Must(t, testkit.Admin, "PUT", entrancePath, map[string]any{"node": "alpha"}, nil)
		var got door
		if e.Must(t, ann, "GET", entrancePath, nil, &got); got.Node == nil || got.Problem != nil || got.Lost != nil {
			t.Errorf("%+v", got)
		}
	})
}

// The token of the qits app names its phone, and lives on for minutes after the phone was removed (qits-5348).
func TestAPhoneAddsItselfAndNoOtherDevice(t *testing.T) {
	e := testkit.Start(t)
	const phone, other = "3f2a9c1e-0000-4000-8000-0000000000aa", "3f2a9c1e-0000-4000-8000-0000000000bb"
	for _, of := range []string{annID, "qits:admin"} {
		caller := "phone " + phone + " of " + of
		e.Refused(t, 403, "other-device", caller, "POST", devicesPath, theDevice("new", nil))
		e.Refused(t, 403, "other-device", caller, "POST", devicesPath, theDevice("new", map[string]any{"id": other}))
	}
	// It moves here with the id it has, and asks again when the answer was lost.
	caller := "phone " + phone + " of " + annID
	for _, id := range []string{phone, strings.ToUpper(phone)} {
		if d := addDevice(t, e, caller, "phone", map[string]any{"id": id}); d.ID != phone || d.Owner != annID {
			t.Errorf("%+v", d)
		}
	}
	// The browser, a computer and an older app have no such claim.
	addDevice(t, e, ann, "laptop", nil)
	addDevice(t, e, ann, "tablet", map[string]any{"id": other})
}

func TestDeviceClients(t *testing.T) {
	e, _, _ := entrance(t)

	// Explicit client and fallback rules on POST, GET, list, config, and DELETE.
	wg := addDevice(t, e, ann, "phone", map[string]any{"publicKey": testkit.Key("phone-wg")})
	if wg.Client != "wireguard" || wg.Managed {
		t.Fatalf("omitted unmanaged client = %+v", wg)
	}
	qitsApp := addDevice(t, e, ann, "phone", map[string]any{"managed": true, "publicKey": testkit.Key("phone-qits-app")})
	if qitsApp.Client != "qits-app" || !qitsApp.Managed {
		t.Fatalf("omitted managed client = %+v", qitsApp)
	}
	otherApp := addDevice(t, e, ann, "phone", map[string]any{"client": "other-app", "managed": true, "publicKey": testkit.Key("phone-other-app")})
	if otherApp.Client != "other-app" || !otherApp.Managed {
		t.Fatalf("explicit managed client = %+v", otherApp)
	}
	customWG := addDevice(t, e, ann, "laptop", map[string]any{"client": "wg-work", "managed": false, "publicKey": testkit.Key("laptop-wg-work")})
	if customWG.Client != "wg-work" || customWG.Managed {
		t.Fatalf("explicit unmanaged client = %+v", customWG)
	}

	// Distinct clients under the same (owner, name) get distinct IDs and IP addresses.
	if wg.ID == qitsApp.ID || wg.ID == otherApp.ID || qitsApp.ID == otherApp.ID {
		t.Errorf("expected distinct IDs: %s, %s, %s", wg.ID, qitsApp.ID, otherApp.ID)
	}
	if wg.Address == qitsApp.Address || wg.Address == otherApp.Address || qitsApp.Address == otherApp.Address {
		t.Errorf("expected distinct addresses: %s, %s, %s", wg.Address, qitsApp.Address, otherApp.Address)
	}

	// Listed deterministically by (owner, name, client).
	var listed struct{ Devices []dev }
	e.Must(t, ann, "GET", devicesPath, nil, &listed)
	gotOrder := make([]string, 0, len(listed.Devices))
	for _, d := range listed.Devices {
		gotOrder = append(gotOrder, d.Name+"/"+d.Client)
	}
	if got, want := strings.Join(gotOrder, ","), "laptop/wg-work,phone/other-app,phone/qits-app,phone/wireguard"; got != want {
		t.Errorf("list order = %q, want %q", got, want)
	}

	// Single GET returns client.
	var fetched dev
	e.Must(t, ann, "GET", devicesPath+"/"+otherApp.ID, nil, &fetched)
	if fetched.Client != "other-app" {
		t.Errorf("GET device client = %q, want other-app", fetched.Client)
	}

	// WireGuard config header includes <name>/<client>.
	var conn struct{ Config string }
	e.Must(t, ann, "GET", devicesPath+"/"+otherApp.ID+"/connection", nil, &conn)
	wantHeader := fmt.Sprintf("# phone/other-app (%s)\n", otherApp.ID)
	if !strings.HasPrefix(conn.Config, wantHeader) {
		t.Errorf("config header = %q, want prefix %q", conn.Config, wantHeader)
	}

	// Duplicate active (owner, name, client) returns 409 name-taken.
	e.Refused(t, 409, "name-taken", ann, "POST", devicesPath, theDevice("phone", map[string]any{"client": "other-app", "publicKey": testkit.Key("dup-other-app")}))
	e.Refused(t, 409, "name-taken", ann, "POST", devicesPath, theDevice("phone", map[string]any{"managed": true, "publicKey": testkit.Key("dup-qits-app")}))
	e.Refused(t, 409, "name-taken", ann, "POST", devicesPath, theDevice("phone", map[string]any{"publicKey": testkit.Key("dup-wg")}))

	// Idempotent POST with same (owner, publicKey) returns 200 with original name and client.
	status, _, body := e.Call(t, ann, "POST", devicesPath, map[string]any{"name": "renamed", "client": "different-app", "managed": false, "publicKey": otherApp.PublicKey})
	var idem dev
	if err := json.Unmarshal(body, &idem); status != 200 || err != nil || idem.ID != otherApp.ID || idem.Name != "phone" || idem.Client != "other-app" || !idem.Managed {
		t.Errorf("idempotent retry: %d %s", status, body)
	}

	// Removing one client frees only its (owner, name, client) slot and publishes client in DeviceRemoved.
	e.Events.Take("DeviceRemoved")
	var removed dev
	e.Must(t, ann, "DELETE", devicesPath+"/"+otherApp.ID, nil, &removed)
	if removed.Client != "other-app" || removed.RemovedAt == nil {
		t.Errorf("DELETE device = %+v", removed)
	}
	events := e.Events.Take("DeviceRemoved")
	if len(events) != 1 || events[0].Description != "the device phone/other-app is removed" {
		t.Errorf("DeviceRemoved events = %+v", events)
	} else {
		raw, err := json.Marshal(events[0].Payload)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"client":"other-app"`) {
			t.Errorf("DeviceRemoved payload missing client: %s", raw)
		}
	}

	// Re-adding the freed (owner, name, client) succeeds; other active clients still collide.
	readded := addDevice(t, e, ann, "phone", map[string]any{"client": "other-app", "publicKey": testkit.Key("phone-other-app-2")})
	if readded.Client != "other-app" || readded.ID == otherApp.ID {
		t.Errorf("readded = %+v", readded)
	}
	e.Refused(t, 409, "name-taken", ann, "POST", devicesPath, theDevice("phone", map[string]any{"client": "qits-app", "publicKey": testkit.Key("dup-qits-app-2")}))
}

func TestMigrationV0050DeviceClient(t *testing.T) {
	const v0050 = "V0050__device_client.sql"
	cfg, err := pgxpool.ParseConfig(pgtest.Database(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	before := fstest.MapFS{}
	for _, name := range names {
		if name >= v0050 {
			continue
		}
		data, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatal(err)
		}
		before[name] = &fstest.MapFile{Data: data}
	}
	if _, err := db.Migrate(t.Context(), pool, before, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Seed pre-migration rows: active/removed, managed/unmanaged.
	if _, err := pool.Exec(t.Context(), `INSERT INTO device (id, owner, name, public_key, address, managed, created_at, created_by, removed_at, removed_by, removed_reason) VALUES
		($1, $5, 'phone',  'k1', '100.99.0.1', true,  now(), 'test', NULL,  NULL,   NULL),
		($2, $5, 'laptop', 'k2', '100.99.0.2', false, now(), 'test', NULL,  NULL,   NULL),
		($3, $5, 'old-m',  'k3', '100.99.0.3', true,  now(), 'test', now(), 'test', 'removed'),
		($4, $5, 'old-u',  'k4', '100.99.0.4', false, now(), 'test', now(), 'test', 'removed')`,
		testkit.ID(1), testkit.ID(2), testkit.ID(3), testkit.ID(4), annID); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Migrate(t.Context(), pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Verify backfill of existing rows.
	wantClient := map[string]string{
		testkit.ID(1): "qits-app",
		testkit.ID(2): "wireguard",
		testkit.ID(3): "qits-app",
		testkit.ID(4): "wireguard",
	}
	rows, err := pool.Query(t.Context(), "SELECT id::text, client FROM device")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var id, client string
		if err := rows.Scan(&id, &client); err != nil {
			t.Fatal(err)
		}
		if want := wantClient[id]; client != want {
			t.Errorf("row %s: client = %q, want %q", id, client, want)
		}
		seen++
	}
	if seen != len(wantClient) {
		t.Fatalf("got %d rows, want %d", seen, len(wantClient))
	}

	// Rolling-upgrade compatibility: omitting client uses DEFAULT 'wireguard'.
	var defaultClient string
	if err := pool.QueryRow(t.Context(), `INSERT INTO device (id, owner, name, public_key, address, managed, created_at, created_by)
		VALUES ($1, $2, 'phone', 'k5', '100.99.0.5', false, now(), 'test') RETURNING client`,
		testkit.ID(5), annID).Scan(&defaultClient); err != nil {
		t.Fatalf("omitting client failed: %v", err)
	}
	if defaultClient != "wireguard" {
		t.Errorf("default client = %q, want wireguard", defaultClient)
	}

	// Same (owner, name) with another client succeeds.
	if _, err := pool.Exec(t.Context(), `INSERT INTO device (id, owner, name, client, public_key, address, managed, created_at, created_by)
		VALUES ($1, $2, 'phone', 'other-app', 'k6', '100.99.0.6', true, now(), 'test')`,
		testkit.ID(6), annID); err != nil {
		t.Fatalf("distinct client with same name failed: %v", err)
	}

	// Duplicate active (owner, name, client) is rejected by unique index device_name.
	if _, err := pool.Exec(t.Context(), `INSERT INTO device (id, owner, name, client, public_key, address, managed, created_at, created_by)
		VALUES ($1, $2, 'phone', 'qits-app', 'k7', '100.99.0.7', true, now(), 'test')`,
		testkit.ID(7), annID); err == nil {
		t.Error("expected unique index violation for duplicate active (owner, name, client)")
	}

	// Invalid client is rejected by CHECK constraint.
	if _, err := pool.Exec(t.Context(), `INSERT INTO device (id, owner, name, client, public_key, address, managed, created_at, created_by)
		VALUES ($1, $2, 'tablet', 'Bad_Client', 'k8', '100.99.0.8', false, now(), 'test')`,
		testkit.ID(8), annID); err == nil {
		t.Error("expected CHECK constraint violation for invalid client")
	}

	// Active row reusing a removed row's (owner, name, client) succeeds.
	if _, err := pool.Exec(t.Context(), `INSERT INTO device (id, owner, name, client, public_key, address, managed, created_at, created_by)
		VALUES ($1, $2, 'old-m', 'qits-app', 'k9', '100.99.0.9', true, now(), 'test')`,
		testkit.ID(9), annID); err != nil {
		t.Fatalf("reusing removed (owner, name, client) failed: %v", err)
	}
}

func TestMigrationV0051DeviceClientVersion(t *testing.T) {
	const v0051 = "V0051__device_client_version.sql"
	cfg, err := pgxpool.ParseConfig(pgtest.Database(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	before := fstest.MapFS{}
	for _, name := range names {
		if name >= v0051 {
			continue
		}
		data, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatal(err)
		}
		before[name] = &fstest.MapFile{Data: data}
	}
	if _, err := db.Migrate(t.Context(), pool, before, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Pre-migration rows: active and removed.
	if _, err := pool.Exec(t.Context(), `INSERT INTO device (id, owner, name, client, public_key, address, managed, created_at, created_by, removed_at, removed_by, removed_reason) VALUES
		($1, $3, 'phone', 'qits-app', 'k1', '100.99.0.1', true,  now(), 'test', NULL,  NULL,   NULL),
		($2, $3, 'old',   'wireguard','k2', '100.99.0.2', false, now(), 'test', now(), 'test', 'removed')`,
		testkit.ID(1), testkit.ID(2), annID); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Migrate(t.Context(), pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Existing pre-migration rows stay valid with NULL version and timestamp.
	rows, err := pool.Query(t.Context(), "SELECT id::text, client_version, client_version_updated_at FROM device")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var id string
		var version *string
		var updatedAt *time.Time
		if err := rows.Scan(&id, &version, &updatedAt); err != nil {
			t.Fatal(err)
		}
		if version != nil || updatedAt != nil {
			t.Errorf("row %s: got (%v, %v), want (nil, nil)", id, version, updatedAt)
		}
		seen++
	}
	if seen != 2 {
		t.Fatalf("got %d rows, want 2", seen)
	}

	// Rolling-upgrade compatibility: omitting both new columns succeeds with (NULL, NULL).
	var v *string
	var u *time.Time
	if err := pool.QueryRow(t.Context(), `INSERT INTO device (id, owner, name, client, public_key, address, managed, created_at, created_by)
		VALUES ($1, $2, 'legacy', 'wireguard', 'k3', '100.99.0.3', false, now(), 'test') RETURNING client_version, client_version_updated_at`,
		testkit.ID(3), annID).Scan(&v, &u); err != nil {
		t.Fatalf("omitting client_version columns failed: %v", err)
	}
	if v != nil || u != nil {
		t.Errorf("default values = (%v, %v), want (nil, nil)", v, u)
	}

	// Valid (client_version, client_version_updated_at) pairs succeed (CalVer, semver, dev, max 64 chars).
	for i, ver := range []string{"2027.102.140414", "1.2.3-rc.1+42", "dev", strings.Repeat("a", 64)} {
		if _, err := pool.Exec(t.Context(), `INSERT INTO device (id, owner, name, client, client_version, client_version_updated_at, public_key, address, managed, created_at, created_by)
			VALUES ($1, $2, $3, 'qits-app', $4, now(), $5, $6::inet, true, now(), 'test')`,
			testkit.ID(10+i), annID, fmt.Sprintf("v-%d", i), ver, fmt.Sprintf("kv-%d", i), fmt.Sprintf("100.99.0.%d", 10+i)); err != nil {
			t.Errorf("valid client_version %q rejected: %v", ver, err)
		}
	}

	// Pair constraint rejects (non-null, NULL) and (NULL, non-null).
	if _, err := pool.Exec(t.Context(), `INSERT INTO device (id, owner, name, client, client_version, client_version_updated_at, public_key, address, managed, created_at, created_by)
		VALUES ($1, $2, 'pair-a', 'qits-app', '2027.102.140414', NULL, 'kp1', '100.99.0.20', true, now(), 'test')`,
		testkit.ID(20), annID); err == nil {
		t.Error("expected pair CHECK violation when client_version is set without client_version_updated_at")
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO device (id, owner, name, client, client_version, client_version_updated_at, public_key, address, managed, created_at, created_by)
		VALUES ($1, $2, 'pair-b', 'qits-app', NULL, now(), 'kp2', '100.99.0.21', true, now(), 'test')`,
		testkit.ID(21), annID); err == nil {
		t.Error("expected pair CHECK violation when client_version_updated_at is set without client_version")
	}

	// Format CHECK constraint rejects invalid versions.
	for i, bad := range []string{"", "-1.0", ".1.0", "bad version", "1.0/2", strings.Repeat("a", 65)} {
		if _, err := pool.Exec(t.Context(), `INSERT INTO device (id, owner, name, client, client_version, client_version_updated_at, public_key, address, managed, created_at, created_by)
			VALUES ($1, $2, $3, 'qits-app', $4, now(), $5, $6::inet, true, now(), 'test')`,
			testkit.ID(30+i), annID, fmt.Sprintf("bad-%d", i), bad, fmt.Sprintf("kb-%d", i), fmt.Sprintf("100.99.0.%d", 30+i)); err == nil {
			t.Errorf("expected format CHECK violation for invalid client_version %q", bad)
		}
	}
}

func TestDeviceClientVersion(t *testing.T) {
	e, alpha, _ := entrance(t)
	revisionOf := func(m *machine) int64 {
		t.Helper()
		var out struct{ Revision int64 }
		_, raw := m.peers(t)
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out.Revision
	}

	// 1. Registering without clientVersion stores null and serializes explicit null fields.
	status, _, raw := e.Call(t, ann, "POST", devicesPath, theDevice("unversioned", map[string]any{"client": "wireguard"}))
	if status != 201 {
		t.Fatalf("POST unversioned: %d %s", status, raw)
	}
	if !strings.Contains(string(raw), `"clientVersion":null`) || !strings.Contains(string(raw), `"clientVersionUpdatedAt":null`) {
		t.Errorf("expected explicit null version fields in JSON: %s", raw)
	}
	var unversioned dev
	if err := json.Unmarshal(raw, &unversioned); err != nil {
		t.Fatal(err)
	}
	if unversioned.ClientVersion != nil || unversioned.ClientVersionUpdatedAt != nil {
		t.Errorf("expected nil version fields: %+v", unversioned)
	}

	// 2. Registering with valid clientVersion sets clientVersion and clientVersionUpdatedAt == createdAt.
	t0 := e.Clock.Now().UTC().Truncate(time.Second)
	phone := addDevice(t, e, ann, "phone", map[string]any{
		"client": "qits-app", "managed": true, "clientVersion": "2027.102.140414",
	})
	if phone.ClientVersion == nil || *phone.ClientVersion != "2027.102.140414" {
		t.Fatalf("phone.ClientVersion = %v", phone.ClientVersion)
	}
	if phone.ClientVersionUpdatedAt == nil || !phone.ClientVersionUpdatedAt.Equal(phone.CreatedAt) || !phone.ClientVersionUpdatedAt.Equal(t0) {
		t.Fatalf("phone.ClientVersionUpdatedAt = %v, createdAt = %v, t0 = %v", phone.ClientVersionUpdatedAt, phone.CreatedAt, t0)
	}

	// Semver and dev formats are accepted on registration.
	sem := addDevice(t, e, ann, "win", map[string]any{"client": "windows-app", "clientVersion": "1.2.3-rc.1+42"})
	if sem.ClientVersion == nil || *sem.ClientVersion != "1.2.3-rc.1+42" {
		t.Errorf("semver clientVersion = %v", sem.ClientVersion)
	}
	devBuild := addDevice(t, e, ann, "devbox", map[string]any{"client": "cli", "clientVersion": "dev"})
	if devBuild.ClientVersion == nil || *devBuild.ClientVersion != "dev" {
		t.Errorf("dev clientVersion = %v", devBuild.ClientVersion)
	}

	// Invalid clientVersion on POST returns 400 invalid-request.
	for _, bad := range []string{"-1.0", ".1.0", "1.0 beta", "1.0/2", strings.Repeat("v", 65)} {
		e.Refused(t, 400, "invalid-request", ann, "POST", devicesPath, theDevice("badver", map[string]any{"clientVersion": bad}))
	}

	// 3. Idempotent POST retry semantics.
	revBefore := revisionOf(alpha)
	e.Clock.Add(5 * time.Minute)
	// Retry omitting clientVersion preserves existing version and timestamp.
	status, _, body := e.Call(t, ann, "POST", devicesPath, map[string]any{"name": "other", "client": "other", "publicKey": phone.PublicKey})
	var retry dev
	if err := json.Unmarshal(body, &retry); status != 200 || err != nil {
		t.Fatalf("retry without version: %d %s", status, body)
	}
	if retry.ClientVersion == nil || *retry.ClientVersion != "2027.102.140414" || !retry.ClientVersionUpdatedAt.Equal(*phone.ClientVersionUpdatedAt) {
		t.Errorf("retry without version mutated version/timestamp: %+v", retry)
	}
	// Retry with same clientVersion does NOT churn clientVersionUpdatedAt.
	status, _, body = e.Call(t, ann, "POST", devicesPath, map[string]any{"name": "other", "client": "other", "clientVersion": "2027.102.140414", "publicKey": phone.PublicKey})
	retry = dev{}
	if err := json.Unmarshal(body, &retry); status != 200 || err != nil {
		t.Fatalf("retry same version: %d %s", status, body)
	}
	if !retry.ClientVersionUpdatedAt.Equal(*phone.ClientVersionUpdatedAt) {
		t.Errorf("retry with same version churned timestamp: got %v, want %v", retry.ClientVersionUpdatedAt, phone.ClientVersionUpdatedAt)
	}
	// Retry with invalid clientVersion fails with 400 invalid-request.
	e.Refused(t, 400, "invalid-request", ann, "POST", devicesPath, map[string]any{"name": "phone", "clientVersion": "bad version", "publicKey": phone.PublicKey})

	// Retry with different valid clientVersion updates version & timestamp, preserves name/client/managed, and does NOT bump revision.
	t1 := e.Clock.Now().UTC().Truncate(time.Second)
	status, _, body = e.Call(t, ann, "POST", devicesPath, map[string]any{"name": "renamed", "client": "other-app", "managed": false, "clientVersion": "2027.103.100000", "publicKey": phone.PublicKey})
	retry = dev{}
	if err := json.Unmarshal(body, &retry); status != 200 || err != nil {
		t.Fatalf("retry new version: %d %s", status, body)
	}
	if retry.Name != "phone" || retry.Client != "qits-app" || !retry.Managed {
		t.Errorf("retry mutated immutable fields: %+v", retry)
	}
	if retry.ClientVersion == nil || *retry.ClientVersion != "2027.103.100000" || retry.ClientVersionUpdatedAt == nil || !retry.ClientVersionUpdatedAt.Equal(t1) {
		t.Errorf("retry new version = %+v, want 2027.103.100000 at %v", retry, t1)
	}
	// Retry setting version on a previously unversioned device succeeds without bumping revision.
	status, _, body = e.Call(t, ann, "POST", devicesPath, map[string]any{"name": "unversioned", "clientVersion": "2027.103.100000", "publicKey": unversioned.PublicKey})
	retry = dev{}
	if err := json.Unmarshal(body, &retry); status != 200 || err != nil || retry.ClientVersion == nil || *retry.ClientVersion != "2027.103.100000" {
		t.Fatalf("retry unversioned -> versioned: %d %s", status, body)
	}
	if got := revisionOf(alpha); got != revBefore {
		t.Errorf("idempotent retry bumped revision: %d -> %d", revBefore, got)
	}

	// 4. PUT /nodes/api/devices/{device}/client-version
	putPath := devicesPath + "/" + phone.ID + "/client-version"
	// Unauthenticated -> 401.
	if st, _, _ := e.Call(t, "", "PUT", putPath, map[string]any{"clientVersion": "2027.104.100000"}); st != 401 {
		t.Errorf("PUT unauthenticated: %d, want 401", st)
	}
	// Non-person callers -> 403 people-only.
	for _, caller := range []string{"qits:agent", "qits:desk", "qits:system", "dev-qits-ci", "acting " + testkit.QitsIdp} {
		e.Refused(t, 403, "people-only", caller, "PUT", putPath, map[string]any{"clientVersion": "2027.104.100000"})
	}
	// Invalid payloads -> 400 invalid-request.
	for _, bad := range []any{"{", map[string]any{}, map[string]any{"clientVersion": ""}, map[string]any{"clientVersion": "-1.0"}, map[string]any{"clientVersion": "has space"}, map[string]any{"clientVersion": strings.Repeat("a", 65)}} {
		e.Refused(t, 400, "invalid-request", ann, "PUT", putPath, bad)
	}
	// Invalid UUID, unknown device, other person's device -> 404 unknown-device.
	e.Refused(t, 404, "unknown-device", ann, "PUT", devicesPath+"/not-a-uuid/client-version", map[string]any{"clientVersion": "2027.104.100000"})
	e.Refused(t, 404, "unknown-device", ann, "PUT", devicesPath+"/"+testkit.ID(99)+"/client-version", map[string]any{"clientVersion": "2027.104.100000"})
	e.Refused(t, 404, "unknown-device", bob, "PUT", putPath, map[string]any{"clientVersion": "2027.104.100000"})

	// Owner, admins, and qits-idp may update; no network revision bump.
	for i, caller := range []string{ann, testkit.Admin, "qits:admin-agent", "qits:desk-admin", testkit.QitsIdp} {
		e.Clock.Add(time.Minute)
		at := e.Clock.Now().UTC().Truncate(time.Second)
		ver := fmt.Sprintf("2027.104.%06d", i+1)
		var updated dev
		e.Must(t, caller, "PUT", putPath, map[string]any{"clientVersion": ver}, &updated)
		if updated.ClientVersion == nil || *updated.ClientVersion != ver || updated.ClientVersionUpdatedAt == nil || !updated.ClientVersionUpdatedAt.Equal(at) {
			t.Errorf("%s PUT got %+v, want %s at %v", caller, updated, ver, at)
		}
	}
	// Re-submitting the same version is idempotent and refreshes clientVersionUpdatedAt.
	e.Clock.Add(time.Minute)
	refreshedAt := e.Clock.Now().UTC().Truncate(time.Second)
	var refreshed dev
	e.Must(t, ann, "PUT", putPath, map[string]any{"clientVersion": "2027.104.000005"}, &refreshed)
	if refreshed.ClientVersion == nil || *refreshed.ClientVersion != "2027.104.000005" || !refreshed.ClientVersionUpdatedAt.Equal(refreshedAt) {
		t.Errorf("same-version PUT did not refresh timestamp: %+v, want %v", refreshed, refreshedAt)
	}
	if got := revisionOf(alpha); got != revBefore {
		t.Errorf("PUT client-version bumped revision: %d -> %d", revBefore, got)
	}

	// Consistent across GET, list, and DELETE.
	var fetched dev
	e.Must(t, ann, "GET", devicesPath+"/"+phone.ID, nil, &fetched)
	if fetched.ClientVersion == nil || *fetched.ClientVersion != "2027.104.000005" || !fetched.ClientVersionUpdatedAt.Equal(refreshedAt) {
		t.Errorf("GET device = %+v", fetched)
	}
	var listed struct{ Devices []dev }
	e.Must(t, ann, "GET", devicesPath, nil, &listed)
	foundPhone := false
	for _, d := range listed.Devices {
		if d.ID == phone.ID {
			foundPhone = true
			if d.ClientVersion == nil || *d.ClientVersion != "2027.104.000005" || !d.ClientVersionUpdatedAt.Equal(refreshedAt) {
				t.Errorf("list device = %+v", d)
			}
		}
	}
	if !foundPhone {
		t.Fatal("phone missing from list")
	}

	// Removing device returns its last version and refuses subsequent PUT with 409 device-removed.
	var removed dev
	e.Must(t, ann, "DELETE", devicesPath+"/"+phone.ID, nil, &removed)
	if removed.ClientVersion == nil || *removed.ClientVersion != "2027.104.000005" || !removed.ClientVersionUpdatedAt.Equal(refreshedAt) {
		t.Errorf("DELETE device = %+v", removed)
	}
	e.Refused(t, 409, "device-removed", ann, "PUT", putPath, map[string]any{"clientVersion": "2027.105.000001"})
	e.Refused(t, 409, "device-removed", testkit.Admin, "PUT", putPath, map[string]any{"clientVersion": "2027.105.000001"})
}

func TestListDeviceClientVersions(t *testing.T) {
	const versionsPath = "/nodes/api/devices/client-versions"
	e := testkit.Start(t)

	// Empty state returns {"versions":[]} (never null).
	status, _, raw := e.Call(t, testkit.Admin, "GET", versionsPath, nil)
	if status != 200 || strings.TrimSpace(string(raw)) != `{"versions":[]}` {
		t.Fatalf("empty GET: %d %s", status, raw)
	}

	// Unauthenticated -> 401; plain person and no-role -> 403.
	if st, _, _ := e.Call(t, "", "GET", versionsPath, nil); st != 401 {
		t.Errorf("unauthenticated: %d, want 401", st)
	}
	for _, caller := range []string{ann, "qits:stranger"} {
		if st, _, _ := e.Call(t, caller, "GET", versionsPath, nil); st != 403 {
			t.Errorf("%s: %d, want 403", caller, st)
		}
	}

	// Seed devices across multiple owners, clients, versions, unversioned, and removed.
	t1 := e.Clock.Now().UTC().Truncate(time.Second)
	d1 := addDevice(t, e, ann, "phone", map[string]any{"client": "qits-app", "managed": true, "clientVersion": "2027.102.140414"})
	e.Clock.Add(2 * time.Minute)
	t2 := e.Clock.Now().UTC().Truncate(time.Second)
	d2 := addDevice(t, e, bob, "pixel", map[string]any{"client": "qits-app", "managed": true, "clientVersion": "2027.102.140414"})
	e.Clock.Add(time.Minute)
	t3 := e.Clock.Now().UTC().Truncate(time.Second)
	d3 := addDevice(t, e, ann, "vault-phone", map[string]any{"client": "vault-app", "managed": true, "clientVersion": "2027.101.090000"})
	d4 := addDevice(t, e, bob, "old-app", map[string]any{"client": "qits-app", "managed": true, "clientVersion": "2027.100.010000"})
	// Unversioned active device -> excluded.
	addDevice(t, e, ann, "manual", map[string]any{"client": "wireguard"})
	// Removed versioned device -> excluded.
	removed := addDevice(t, e, ann, "gone", map[string]any{"client": "retired-app", "clientVersion": "2026.1201.000000"})
	e.Must(t, ann, "DELETE", devicesPath+"/"+removed.ID, nil, nil)

	type entry struct {
		Client        string    `json:"client"`
		ClientVersion string    `json:"clientVersion"`
		DeviceCount   int32     `json:"deviceCount"`
		LastUpdatedAt time.Time `json:"lastUpdatedAt"`
	}
	want := []entry{
		{Client: "qits-app", ClientVersion: "2027.100.010000", DeviceCount: 1, LastUpdatedAt: t3},
		{Client: "qits-app", ClientVersion: "2027.102.140414", DeviceCount: 2, LastUpdatedAt: t2},
		{Client: "vault-app", ClientVersion: "2027.101.090000", DeviceCount: 1, LastUpdatedAt: t3},
	}

	// All reader roles + qits:system succeed.
	for _, caller := range []string{testkit.Admin, "qits:admin-agent", "qits:desk-admin", "qits:desk", "qits:agent", "qits:system", "dev-qits-ci"} {
		st, _, body := e.Call(t, caller, "GET", versionsPath, nil)
		if st != 200 {
			t.Fatalf("%s: %d %s", caller, st, body)
		}
		var got struct {
			Versions []entry `json:"versions"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("%s unmarshal: %v", caller, err)
		}
		if len(got.Versions) != len(want) {
			t.Fatalf("%s: got %+v, want %+v", caller, got.Versions, want)
		}
		for i := range want {
			if got.Versions[i].Client != want[i].Client ||
				got.Versions[i].ClientVersion != want[i].ClientVersion ||
				got.Versions[i].DeviceCount != want[i].DeviceCount ||
				!got.Versions[i].LastUpdatedAt.Equal(want[i].LastUpdatedAt) {
				t.Errorf("%s[%d]: got %+v, want %+v", caller, i, got.Versions[i], want[i])
			}
		}
		// Zero PII in response body.
		text := string(body)
		for _, pii := range []string{
			annID, d1.Owner, d2.Owner, d1.ID, d2.ID, d3.ID, d4.ID,
			d1.Name, d2.Name, d3.Name, d4.Name,
			d1.PublicKey, d2.PublicKey, d1.Address, d2.Address,
			"retired-app", "wireguard", t1.Format(time.RFC3339),
		} {
			if strings.Contains(text, pii) {
				t.Errorf("%s response leaked %q: %s", caller, pii, text)
			}
		}
	}
}
