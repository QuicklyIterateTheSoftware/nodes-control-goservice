package server_test

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const (
	devicesPath  = "/nodes/api/devices"
	entrancePath = "/nodes/api/device-entrance"
	annID        = "0f6f1a30-0000-4000-8000-00000000000a"
	ann          = "person " + annID
	bob          = "person 0f6f1a30-0000-4000-8000-00000000000b"
)

type dev struct {
	ID, Owner, Name, PublicKey, Address, CreatedBy string
	Managed                                        bool
	LastSeenAt, RemovedAt                          *time.Time
	RemovedBy, RemovedReason                       *string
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
	if phone.Owner != annID || phone.CreatedBy != annID || phone.Address != "100.99.0.1" || !phone.Managed || phone.LastSeenAt != nil || phone.RemovedAt != nil {
		t.Errorf("%+v", phone)
	}
	if other := addDevice(t, e, bob, "phone", map[string]any{"publicKey": testkit.Key("bobs")}); other.Address != "100.99.0.2" || other.Managed {
		t.Errorf("%+v", other)
	}
	// An app that lost the answer asks again. The name is that of the first time.
	status, _, body := e.Call(t, ann, "POST", devicesPath, map[string]any{"name": "other", "publicKey": phone.PublicKey})
	var again dev
	if err := json.Unmarshal(body, &again); status != 200 || err != nil || again.ID != phone.ID || again.Name != "phone" {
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
	for _, caller := range []string{"qits:agent", "qits:desk", "runner " + testkit.ID(1), "qits:system", "dev-qits-ci", "dev-qits-idp", "prod-qits-idp-goservice", "acting " + testkit.QitsIdp} {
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
	want := fmt.Sprintf(`# phone (%s)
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
		return fmt.Sprintf(`{"deviceId":"%s","owner":"%s","name":"%s","publicKey":"%s","address":"%s","reason":"%s"}`, d.ID, d.Owner, d.Name, d.PublicKey, d.Address, reason)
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
