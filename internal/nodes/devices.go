package nodes

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// The refusals of devices. What belongs to somebody else is not there, for everybody but an admin.
var (
	ErrPeopleOnly      = refusal("people-only", "devices belong to people: only a signed-in person or an admin may ask")
	ErrOwnerRefused    = refusal("owner-refused", "only qits-idp may add a device for somebody else: its owner adds it")
	ErrOtherDevice     = refusal("other-device", "the token is that of a phone, which adds itself by its id and no other device: use the browser")
	ErrUnknownDevice   = refusal("unknown-device", "no such device")
	ErrKeyRemoved      = refusal("key-removed", "the device with this key was removed, and the key never gets in again: make a new pair on the device")
	ErrDeviceKeyInUse  = refusal("key-in-use", "this public key is in use already: make a new pair on the device")
	ErrDeviceIDInUse   = refusal("id-in-use", "this id is or was in use: leave it out for a new one")
	ErrDeviceNameTaken = refusal("name-taken", "the owner has a device of this name for this client already")
	ErrDeviceRemoved   = refusal("device-removed", "the device was removed")
	ErrTooManyDevices  = refusal("too-many-devices", "the owner has %d devices, which is the limit: remove one first", maxOwned)
	ErrTooOften        = refusal("too-many-additions", "%d devices were added for this owner within an hour, which is the limit: try again later", maxAdded)
	ErrOwnerDeleted    = refusal("owner-deleted", "the owner was deleted, and gets no device any more")
	ErrEntranceTaken   = refusal("entrance-elsewhere", "another node is the entrance, and the configs of all devices name it: switch it off first")
)

// deviceCIDR is where the devices have their addresses, beside the nodes: so none can pass as a node.
var deviceCIDR = netip.MustParsePrefix("100.99.0.0/24")

// deviceRoute is what a device sends into its tunnel. It is larger than the shared network of today, as nobody but its owner can
// change a config.
var deviceRoute = netip.MustParsePrefix("10.231.0.0/16")

// privateKeyPlaceholder stands in a config for what only the device knows.
const privateKeyPlaceholder = "<PRIVATE_KEY>"

// maxDevices is as many as there are addresses.
const maxDevices = 254

// maxOwned is how many devices one owner can have, so that nobody takes all addresses. Removed ones do not count.
const maxOwned = 20

// maxAdded is how many can be added for one owner within an hour, also removed ones: their rows stay for ever.
const maxAdded = 2 * maxOwned

// ownerForm is a subject of the idp.
var ownerForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,127}$`)

// clientVersionForm is a reported client version (CalVer, semver, dev, etc.).
var clientVersionForm = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,63}$`)

// Caller is who asks about devices.
type Caller struct {
	Subject string
	// Admin has the devices of everybody, and adds none for them. Service is one that is no person: what it adds has to belong to somebody else.
	Admin, Service bool
	// ForOthers may add devices for somebody else: qits-idp, for whoever it connects.
	ForOthers bool
	// Person has their own ones. Who is neither has none.
	Person bool
	// Phone is the id of the phone whose qits app has the token, "" for every other token.
	Phone string
}

func (c Caller) check() error {
	if !c.Admin && !c.Person {
		return ErrPeopleOnly
	}
	return nil
}

func (c Caller) has(d store.Device) bool { return c.Admin || d.Owner == c.Subject }

// ownerOf writes the id of a person as UserDeleted has it.
func ownerOf(raw string) string {
	if id, err := uuid.Parse(raw); err == nil {
		return id.String()
	}
	return raw
}

func viewDevice(d store.Device) (apigen.Device, error) {
	out := apigen.Device{ID: d.ID, Owner: d.Owner, Name: d.Name, Client: d.Client, ClientVersion: d.ClientVersion, ClientVersionUpdatedAt: d.ClientVersionUpdatedAt, PublicKey: d.PublicKey, Address: d.Address.String(), Managed: d.Managed,
		CreatedAt: d.CreatedAt, CreatedBy: d.CreatedBy, LastSeenAt: d.LastSeenAt, RemovedAt: d.RemovedAt, RemovedBy: d.RemovedBy, RemovedReason: nil}
	if d.RemovedReason != nil {
		reason, err := apigen.ParseDeviceRemovalReason(*d.RemovedReason)
		if err != nil {
			return out, err
		}
		out.RemovedReason = &reason
	}
	return out, nil
}

// Devices are those that the caller has, or of one owner only: "me" is the caller.
func (n *Nodes) Devices(ctx context.Context, c Caller, owner string, removed bool) (apigen.DeviceList, error) {
	out := apigen.DeviceList{Devices: []apigen.Device{}}
	if err := c.check(); err != nil {
		return out, err
	}
	if owner == "me" {
		owner = c.Subject
	}
	owner = ownerOf(owner)
	if !c.Admin && owner != "" && owner != c.Subject {
		return out, nil
	}
	if !c.Admin {
		owner = c.Subject
	}
	rows, err := store.New(n.Pool).ListDevices(ctx, store.ListDevicesParams{Owner: orNil(owner), Removed: removed})
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		v, err := viewDevice(row)
		if err != nil {
			return out, err
		}
		out.Devices = append(out.Devices, v)
	}
	return out, nil
}

// device is one that the caller has.
func device(ctx context.Context, q *store.Queries, c Caller, id string) (d store.Device, _ error) {
	if err := c.check(); err != nil {
		return d, err
	}
	parsed, err := uuid.Parse(id)
	if err != nil {
		return d, ErrUnknownDevice
	}
	d, err = q.GetDevice(ctx, parsed.String())
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !c.has(d) {
		return d, ErrUnknownDevice
	}
	return d, err
}

// Device is one device.
func (n *Nodes) Device(ctx context.Context, c Caller, id string) (out apigen.Device, _ error) {
	d, err := device(ctx, store.New(n.Pool), c, id)
	if err != nil {
		return out, err
	}
	return viewDevice(d)
}

// wantedDevice is what somebody asks for, checked. Its address is chosen later.
func wantedDevice(c Caller, r apigen.DeviceRequest) (out store.InsertDeviceParams, _ error) {
	if err := c.check(); err != nil {
		return out, err
	}
	if r.Owner == "me" { // as in the list
		r.Owner = ""
	}
	owner := ownerOf(cmp.Or(r.Owner, c.Subject))
	managed := r.Managed != nil && *r.Managed
	client := r.Client
	if client == "" {
		if managed {
			client = "qits-app"
		} else {
			client = "wireguard"
		}
	}
	switch {
	case !label.MatchString(r.Name):
		return out, Invalid("name is %.80q, and not 1 to 63 lower-case letters, digits and inner hyphens", r.Name)
	case !label.MatchString(client):
		return out, Invalid("client is %.80q, and not 1 to 63 lower-case letters, digits and inner hyphens", r.Client)
	case r.ClientVersion != "" && !clientVersionForm.MatchString(r.ClientVersion):
		return out, Invalid("clientVersion is %.80q, and not 1 to 64 ASCII characters starting with a letter or digit (letters, digits, '.', '_', '+', '-')", r.ClientVersion)
	case !validKey(r.PublicKey):
		return out, Invalid("publicKey is a WireGuard public key: 44 characters of base64")
	case !soundKey(r.PublicKey):
		return out, Invalid("publicKey is no key that WireGuard makes: make a new pair on the device")
	case !ownerForm.MatchString(owner):
		return out, Invalid("owner is %.80q, and no subject of the idp", r.Owner)
	case c.Service && owner == ownerOf(c.Subject): // also when it names itself
		return out, Invalid("owner is missing, or the service itself: a service has no devices of its own")
	case owner != c.Subject && !c.ForOthers:
		return out, ErrOwnerRefused
	}
	if r.ID != "" {
		id, err := uuid.Parse(r.ID)
		if err != nil {
			return out, Invalid("id is %.80q, and no UUID", r.ID)
		}
		r.ID = id.String()
	}
	// That token outlives the removal of the phone by minutes, in which it must not come back as another device.
	if c.Phone != "" && !strings.EqualFold(c.Phone, r.ID) {
		return out, ErrOtherDevice
	}
	return store.InsertDeviceParams{ID: r.ID, Owner: owner, Name: r.Name, Client: client, ClientVersion: orNil(r.ClientVersion), PublicKey: r.PublicKey, Managed: managed, CreatedBy: c.Subject}, nil
}

// weakKeyTest is any private key: with a public one that is no real one, every private key gives the same secret.
var weakKeyTest = func() *ecdh.PrivateKey {
	key, err := ecdh.X25519().NewPrivateKey(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		panic(err)
	}
	return key
}()

// soundKey refuses what validKey takes and no device makes: another spelling of a key, with which a removed one would get in again,
// and the weak points, whose secrets everybody knows. X25519 ignores the top bit and counts from 2^255-19 on as from 0.
func soundKey(key string) bool {
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(raw) != 32 || raw[31]&0x80 != 0 {
		return false
	}
	if raw[31] == 0x7f && raw[0] >= 0xed && !slices.ContainsFunc(raw[1:31], func(b byte) bool { return b != 0xff }) {
		return false
	}
	public, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		return false
	}
	_, err = weakKeyTest.ECDH(public)
	return err == nil
}

// AddDevice registers a device. The one that its owner has with this key already is answered as it is, so whoever lost an answer
// can ask again: then made is false.
func (n *Nodes) AddDevice(ctx context.Context, c Caller, r apigen.DeviceRequest) (out apigen.Device, made bool, _ error) {
	row, err := wantedDevice(c, r)
	if err != nil {
		return out, false, err
	}
	err = n.write(ctx, func(t *tx) error {
		d, err := t.GetDeviceByKey(ctx, row.PublicKey)
		if err == nil {
			switch {
			case d.RemovedAt != nil:
				return ErrKeyRemoved
			case d.Owner != row.Owner || row.ID != "" && row.ID != d.ID:
				return ErrDeviceKeyInUse
			}
			if row.ClientVersion != nil && (d.ClientVersion == nil || *d.ClientVersion != *row.ClientVersion) {
				now := n.now()
				d, err = t.UpdateDeviceClientVersion(ctx, store.UpdateDeviceClientVersionParams{
					ID:                     d.ID,
					ClientVersion:          row.ClientVersion,
					ClientVersionUpdatedAt: &now,
				})
				if err != nil {
					return err
				}
			}
			out, err = viewDevice(d)
			return err
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := n.mayAdd(ctx, t, &row); err != nil {
			return err
		}
		now := n.now()
		row.CreatedAt = now
		if row.ClientVersion != nil {
			row.ClientVersionUpdatedAt = &now
		}
		if d, err = t.InsertDevice(ctx, row); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a device is added", "device", d.ID, "owner", d.Owner, "name", d.Name, "client", d.Client, "address", d.Address, "publicKey", d.PublicKey, "by", c.Subject)
		made = true
		if out, err = viewDevice(d); err != nil {
			return err
		}
		return t.devicesChanged(ctx)
	})
	return out, made, err
}

// SetDeviceClientVersion updates clientVersion and clientVersionUpdatedAt on an active device
// without altering WireGuard peers or bumping the network revision.
func (n *Nodes) SetDeviceClientVersion(ctx context.Context, c Caller, id, version string) (out apigen.Device, _ error) {
	if err := c.check(); err != nil {
		return out, err
	}
	if !clientVersionForm.MatchString(version) {
		return out, Invalid("clientVersion is %.80q, and not 1 to 64 ASCII characters starting with a letter or digit (letters, digits, '.', '_', '+', '-')", version)
	}
	err := n.write(ctx, func(t *tx) error {
		d, err := device(ctx, t.Queries, c, id)
		if err != nil {
			return err
		}
		if d.RemovedAt != nil {
			return ErrDeviceRemoved
		}
		now := n.now()
		d, err = t.UpdateDeviceClientVersion(ctx, store.UpdateDeviceClientVersionParams{
			ID:                     d.ID,
			ClientVersion:          &version,
			ClientVersionUpdatedAt: &now,
		})
		if err != nil {
			return err
		}
		out, err = viewDevice(d)
		return err
	})
	return out, err
}

// DeviceClientVersions returns active distinct (client, clientVersion) aggregates across non-removed devices.
func (n *Nodes) DeviceClientVersions(ctx context.Context) (out apigen.DeviceClientVersionList, _ error) {
	out = apigen.DeviceClientVersionList{Versions: []apigen.DeviceClientVersion{}}
	err := n.read(ctx, func(q *store.Queries) error {
		rows, err := q.ListDeviceClientVersions(ctx)
		if err != nil {
			return err
		}
		for _, r := range rows {
			out.Versions = append(out.Versions, apigen.DeviceClientVersion{
				Client:        r.Client,
				ClientVersion: r.ClientVersion,
				DeviceCount:   r.DeviceCount,
				LastUpdatedAt: r.LastUpdatedAt,
			})
		}
		return nil
	})
	return out, err
}

// mayAdd refuses a device that another one, or a node, is in the way of, and gives the others their id and address.
func (n *Nodes) mayAdd(ctx context.Context, t *tx, row *store.InsertDeviceParams) error {
	if person, err := uuid.Parse(row.Owner); err == nil {
		if gone, err := t.IsDeletedPerson(ctx, person.String()); err != nil {
			return err
		} else if gone {
			return ErrOwnerDeleted
		}
	}
	if row.ID == "" {
		id, err := n.newID()
		if err != nil {
			return err
		}
		row.ID = id
	}
	nodes, err := t.ListNodes(ctx)
	if err != nil {
		return err
	}
	for _, node := range nodes {
		if node.ID == row.ID {
			return ErrDeviceIDInUse
		}
		if deref(node.PublicKey) == row.PublicKey {
			return ErrDeviceKeyInUse
		}
	}
	if _, err := t.GetDevice(ctx, row.ID); err == nil { // also a removed one
		return ErrDeviceIDInUse
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	devices, err := t.ListDevices(ctx, store.ListDevicesParams{Owner: nil, Removed: false})
	if err != nil {
		return err
	}
	taken, owned := map[netip.Addr]bool{}, 0
	for _, d := range devices {
		if d.Owner == row.Owner {
			owned++
			if d.Name == row.Name && d.Client == row.Client {
				return ErrDeviceNameTaken
			}
		}
		taken[d.Address] = true
	}
	if owned >= maxOwned {
		return ErrTooManyDevices
	}
	if added, err := t.CountDevicesAdded(ctx, store.CountDevicesAddedParams{Owner: row.Owner, Since: n.now().Add(-time.Hour)}); err != nil {
		return err
	} else if added >= maxAdded {
		return ErrTooOften
	}
	free, ok := Network{CIDR: deviceCIDR}.free(taken)
	if !ok {
		return ErrNetworkFull
	}
	row.Address = free
	return nil
}

// devicesChanged brings the devices to the agent of the entrance. While that is off no list has them, and no agent hears of it.
func (t *tx) devicesChanged(ctx context.Context) error {
	if _, err := t.GetDeviceEntrance(ctx); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	_, err := t.change(ctx)
	return err
}

// RemoveDevice ends a device for good. One that is removed stays as it is.
func (n *Nodes) RemoveDevice(ctx context.Context, c Caller, id string) (out apigen.Device, _ error) {
	err := n.write(ctx, func(t *tx) error {
		d, err := device(ctx, t.Queries, c, id)
		if err != nil {
			return err
		}
		if d.RemovedAt == nil {
			if d, err = n.endDevice(ctx, t, d, apigen.DeviceRemovalReasonRemoved, c.Subject); err != nil {
				return err
			}
		}
		out, err = viewDevice(d)
		return err
	})
	return out, err
}

// UserDeleted removes the devices of a person who is gone, and remembers them: they get no other one.
func (n *Nodes) UserDeleted(ctx context.Context, id string) error {
	return n.write(ctx, func(t *tx) error {
		if err := t.PutDeletedPerson(ctx, store.PutDeletedPersonParams{ID: id, At: n.now()}); err != nil {
			return err
		}
		devices, err := t.ListDevices(ctx, store.ListDevicesParams{Owner: &id, Removed: false})
		if err != nil {
			return err
		}
		for _, d := range devices {
			if _, err := n.endDevice(ctx, t, d, apigen.DeviceRemovalReasonUserDeleted, "qits-idp"); err != nil {
				return err
			}
		}
		return nil
	})
}

func (n *Nodes) endDevice(ctx context.Context, t *tx, d store.Device, reason apigen.DeviceRemovalReason, by string) (store.Device, error) {
	now, why := n.now(), reason.String()
	n.Log.InfoContext(ctx, "a device is removed", "device", d.ID, "owner", d.Owner, "name", d.Name, "client", d.Client, "address", d.Address, "reason", why, "by", by)
	d, err := t.RemoveDevice(ctx, store.RemoveDeviceParams{ID: d.ID, RemovedAt: &now, RemovedBy: &by, RemovedReason: &why})
	if err != nil {
		return d, err
	}
	t.removals = true
	return d, t.devicesChanged(ctx)
}

// TellRemovals publishes the removals that nobody was told of. A sign-in can hang on one, so each stays due until it is published:
// after a crash in between it is told twice.
func (n *Nodes) TellRemovals(ctx context.Context) error {
	dbtx, err := n.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer dbtx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // after a commit there is nothing to roll back
	q := store.New(dbtx)
	rows, err := q.LockUntoldRemovals(ctx)
	if err != nil || len(rows) == 0 {
		return err
	}
	for _, row := range rows {
		d, err := viewDevice(row)
		if err != nil {
			return err
		}
		if err := n.DeviceRemoved(ctx, d); err != nil {
			return fmt.Errorf("the removal of the device %s: %w", d.ID, err)
		}
		if err := q.SetRemovalTold(ctx, row.ID); err != nil {
			return err
		}
	}
	return dbtx.Commit(ctx)
}

// entrance is the node that devices call, with what their configs need of it.
type entrance struct {
	row      store.DeviceEntrance
	node     store.Node
	endpoint string
	dns      netip.Addr
	// unfit says why no device can connect.
	unfit *Refusal
}

// readEntrance is nil while it is off.
func (n *Nodes) readEntrance(ctx context.Context, q *store.Queries) (*entrance, error) {
	row, err := q.GetDeviceEntrance(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	node, err := q.GetNode(ctx, row.NodeID)
	if err != nil {
		return nil, err
	}
	e, err := n.asEntrance(ctx, q, node)
	if err != nil {
		return nil, err
	}
	e.row = row
	return e, nil
}

// asEntrance is what a node would be as the entrance.
func (n *Nodes) asEntrance(ctx context.Context, q *store.Queries, node store.Node) (*entrance, error) {
	e := &entrance{node: node}
	if node.Address == nil {
		e.unfit = refusal("not-joined", "%s has not joined the network", node.TargetName)
		return e, nil
	}
	addresses, err := publicAddresses(ctx, q)
	if err != nil {
		return nil, err
	}
	// By its name, so that a new address of the machine needs no new config.
	if _, endpoints := n.endpoints(node, addresses); len(endpoints) > 0 && endpoints[0].Host != "" {
		e.endpoint = fmt.Sprintf("%s:%d", endpoints[0].Host, endpoints[0].Port)
	} else {
		e.unfit = refusal("no-public-address", "%s has no public address with a name, so no device can call it", node.TargetName)
		return e, nil
	}
	shares, err := q.ListShares(ctx)
	if err != nil {
		return nil, err
	}
	switch s := shareOf(shares, node.ID); {
	case s == nil || s.Dns == nil:
		e.unfit = refusal("no-shared-dns", "%s shares no network with DNS, so a device would reach nothing", node.TargetName)
	case !inside(s.Subnet, []netip.Prefix{deviceRoute}):
		e.unfit = refusal("no-shared-dns", "%s shares %s, and the configs of devices lead to %s only", node.TargetName, s.Subnet, deviceRoute)
	default:
		e.dns = s.Subnet.Addr().Next()
	}
	return e, nil
}

func (e *entrance) view() apigen.DeviceEntrance {
	out := apigen.DeviceEntrance{Node: nil, Endpoint: nil, PublicKey: nil, SetAt: nil, SetBy: nil, Problem: nil, Lost: nil}
	if e == nil {
		return out
	}
	out.Node = &apigen.NodeRef{ID: e.node.ID, Target: e.node.TargetName}
	out.Endpoint, out.PublicKey, out.SetAt, out.SetBy = orNil(e.endpoint), e.node.PublicKey, &e.row.SetAt, &e.row.SetBy
	if e.unfit != nil {
		out.Problem = &e.unfit.Message
	}
	return out
}

// Entrance is the node that devices call.
func (n *Nodes) Entrance(ctx context.Context) (out apigen.DeviceEntrance, _ error) {
	err := n.read(ctx, func(q *store.Queries) error {
		e, err := n.readEntrance(ctx, q)
		if err != nil {
			return err
		}
		if out = e.view(); e == nil {
			out.Problem, out.Lost, err = whyLost(ctx, q)
		}
		return err
	})
	return out, err
}

// The reasons of device_entrance_lost.
const (
	lostRemoved = "removed"
	lostNewKeys = "new-keys"
	lostDeleted = "deleted" // written by versions before nodes-143 only: the entrance cannot be deleted any more
)

// loseEntrance switches the entrance off when its node goes or gets new keys: the configs of all devices have the key of the machine
// that was. An admin decides whether they come in at the one that is there now.
func (n *Nodes) loseEntrance(ctx context.Context, t *tx, node store.Node, reason string) error {
	if here, err := isEntrance(ctx, t.Queries, node.ID); err != nil || !here {
		return err
	}
	n.Log.WarnContext(ctx, "the entrance for devices is off: its node is not the machine that it was", "node", node.ID, "target", node.TargetName, "reason", reason)
	if err := t.PutLostEntrance(ctx, store.PutLostEntranceParams{Target: node.TargetName, Reason: reason, At: n.now()}); err != nil {
		return err
	}
	if err := t.DeleteDeviceEntrance(ctx); err != nil {
		return err
	}
	return t.entranceChanged(ctx, node.ID)
}

// whyLost is nil when somebody switched the entrance off, or nobody ever on.
func whyLost(ctx context.Context, q *store.Queries) (*string, *apigen.DeviceEntranceLost, error) {
	row, err := q.GetLostEntrance(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	reason, err := apigen.ParseDeviceEntranceLostReason(row.Reason)
	if err != nil {
		return nil, nil, err
	}
	what := map[string]string{
		lostRemoved: "was removed from the network", lostNewKeys: "joined again with new keys", lostDeleted: "was deleted",
	}[row.Reason]
	return orNil(fmt.Sprintf("the entrance is off since %s, because %s %s. The configs of before do not work any more: set the entrance again, then every device needs a new one",
		row.At.UTC().Format(time.RFC3339), row.Target, what)), &apigen.DeviceEntranceLost{Node: row.Target, Reason: reason, At: row.At}, nil
}

// OpenEntrance lets the devices in at a node.
func (n *Nodes) OpenEntrance(ctx context.Context, target, by string) (out apigen.DeviceEntrance, _ error) {
	err := n.write(ctx, func(t *tx) error {
		node, err := find(ctx, t.Queries, target)
		if err != nil {
			return err
		}
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		now, err := n.readEntrance(ctx, t.Queries)
		if err != nil {
			return err
		}
		if now != nil && now.node.ID != node.ID {
			return ErrEntranceTaken
		}
		e, err := n.asEntrance(ctx, t.Queries, node)
		if err != nil {
			return err
		}
		if e.unfit != nil {
			return e.unfit
		}
		if now != nil {
			out = now.view()
			return nil
		}
		e.row = store.DeviceEntrance{NodeID: node.ID, SetAt: n.now(), SetBy: by}
		if err := t.DeleteLostEntrance(ctx); err != nil {
			return err
		}
		if err := t.PutDeviceEntrance(ctx, store.PutDeviceEntranceParams{NodeID: node.ID, SetAt: e.row.SetAt, SetBy: by}); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a node is the entrance for devices", "node", node.ID, "target", node.TargetName, "endpoint", e.endpoint, "by", by)
		out = e.view()
		return t.entranceChanged(ctx, node.ID)
	})
	return out, err
}

// CloseEntrance lets no device in any more. They stay registered.
func (n *Nodes) CloseEntrance(ctx context.Context, by string) error {
	return n.write(ctx, func(t *tx) error {
		if err := t.DeleteLostEntrance(ctx); err != nil { // whoever switches it off knows why it is
			return err
		}
		row, err := t.GetDeviceEntrance(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "the entrance for devices is off", "node", row.NodeID, "by", by)
		if err := t.DeleteDeviceEntrance(ctx); err != nil {
			return err
		}
		return t.entranceChanged(ctx, row.NodeID)
	})
}

func (t *tx) entranceChanged(ctx context.Context, node string) error {
	if _, err := t.change(ctx); err != nil {
		return err
	}
	return t.tell(ctx, changeSettings, node)
}

// isEntrance reports whether the devices come in at this node, and so use what it shares.
func isEntrance(ctx context.Context, q *store.Queries, node string) (bool, error) {
	row, err := q.GetDeviceEntrance(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && row.NodeID == node, err
}

// Connection is how a device connects.
func (n *Nodes) Connection(ctx context.Context, c Caller, id string) (out apigen.DeviceConnection, _ error) {
	err := n.read(ctx, func(q *store.Queries) error {
		d, err := device(ctx, q, c, id)
		if err != nil {
			return err
		}
		if d.RemovedAt != nil {
			return ErrDeviceRemoved
		}
		e, err := n.readEntrance(ctx, q)
		switch {
		case err != nil:
			return err
		case e == nil:
			if why, _, err := whyLost(ctx, q); err != nil {
				return err
			} else if why != nil {
				return refusal("no-entrance", "no device can connect now: %s", *why)
			}
			return refusal("no-entrance", "the entrance for devices is off, so there is nothing to connect to yet. The device stays registered")
		case e.unfit != nil:
			return refusal("no-entrance", "no device can connect now: %s", e.unfit.Message)
		}
		out = apigen.DeviceConnection{Device: d.ID, Address: d.Address.String(), AddressRange: deviceCIDR.String(), Dns: e.dns.String(), Domain: n.Domain, Mtu: n.Network.MTU,
			PublicKey: *e.node.PublicKey, Endpoint: e.endpoint, AllowedIps: []string{deviceRoute.String()}, Config: ""}
		out.Config = configOf(d, out)
		return nil
	})
	return out, err
}

func configOf(d store.Device, c apigen.DeviceConnection) string {
	return fmt.Sprintf(`# %s/%s (%s)
[Interface]
PrivateKey = %s
Address = %s/32
DNS = %s
MTU = %d

[Peer]
PublicKey = %s
Endpoint = %s
AllowedIPs = %s
`, d.Name, d.Client, d.ID, privateKeyPlaceholder, c.Address, c.Dns, c.Mtu, c.PublicKey, c.Endpoint, strings.Join(c.AllowedIps, ", "))
}

// addDevices puts the devices into the peer list of the entrance. Every other list is what it was before there were devices.
func addDevices(ctx context.Context, q *store.Queries, out *apigen.PeerList) error {
	if here, err := isEntrance(ctx, q, out.Self.ID); err != nil || !here {
		return err
	}
	devices, err := q.ListDevices(ctx, store.ListDevicesParams{Owner: nil, Removed: false})
	for _, d := range devices {
		out.Self.Devices = append(out.Self.Devices, apigen.PeerDevice{ID: d.ID, Address: d.Address.String(), PublicKey: d.PublicKey})
	}
	return err
}

func validSeen(now time.Time, in []apigen.ReportedDevice) error {
	if len(in) > maxDevices {
		return Invalid("%d devices, more than %d", len(in), maxDevices)
	}
	for _, d := range in {
		if _, err := uuid.Parse(d.ID); err != nil || len(d.ID) != len(uuid.Nil.String()) { // the other forms are none to the database
			return Invalid("%.80q is no id of a device", d.ID)
		}
		if !sane(d.SeenAt) || d.SeenAt.After(now.Add(clockSkew)) {
			return Invalid("seenAt is missing, in the future, or its year is not 2000 to 2100")
		}
	}
	return nil
}

// seeDevices notes when the entrance heard of its devices. No other node has any.
func (t *tx) seeDevices(ctx context.Context, node string, in []apigen.ReportedDevice) error {
	if len(in) == 0 {
		return nil
	}
	if here, err := isEntrance(ctx, t.Queries, node); err != nil || !here {
		return err
	}
	for _, d := range in {
		if err := t.SeeDevice(ctx, store.SeeDeviceParams{ID: d.ID, At: d.SeenAt}); err != nil {
			return err
		}
	}
	return nil
}
