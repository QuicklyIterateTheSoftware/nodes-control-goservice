package contracts_test

import (
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const (
	person = bearer + "person"
	// The qits app on the device phone, signed in as the person.
	app = bearer + "app-of-the-phone"
	// qits-idp, which alone adds devices for others.
	theIdp = bearer + "qits-idp"

	personID       = "0a000000-0000-4000-8000-00000000000a"
	otherPersonID  = "0a000000-0000-4000-8000-00000000000b"
	deviceID       = "0d000000-0000-4000-8000-000000000001"
	entranceSubnet = "10.231.64.0/20"
)

// deviceStates are the provider states of the devices. The person has the device phone, and laptop is the node of the entrance.
func deviceStates(t *testing.T, e *platform, network func()) map[string]func() map[string]any {
	add := func(owner string) {
		e.Must(t, "person "+owner, "POST", "/nodes/api/devices", map[string]any{"name": "phone", "publicKey": testkit.Key("phone"), "owner": owner, "id": deviceID, "managed": true}, nil)
	}
	fits := func() {
		network()
		e.Gateway(t, "laptop")
		e.managing(t, 2, "laptop", otherSwarm, laptopInIt, "10.0.0.0/8", map[string]any{"networks": []any{dockerNetwork("apps", "overlay", "swarm", entranceSubnet)}})
		e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/share", map[string]any{"network": "apps", "subnet": entranceSubnet, "dns": "dev-dns:5300"}, nil)
	}
	open := func() {
		fits()
		add(personID)
		e.Must(t, testkit.Admin, "PUT", "/nodes/api/device-entrance", map[string]any{"node": "laptop"}, nil)
	}
	as := func(caller string, do func()) func() map[string]any {
		return func() map[string]any {
			do()
			return map[string]any{"authorization": caller, "device": deviceID, "owner": personID, "node": "laptop", "other": "platform"}
		}
	}
	const byPerson, byAdmin, byService = ", asked by the person", ", asked by an admin", ", asked by a service"
	return map[string]func() map[string]any{
		"a person without devices" + byPerson:                                        as(person, network),
		"a device of a person" + byPerson:                                            as(person, func() { network(); add(personID) }),
		"a device of a person" + byAdmin:                                             as(admin, func() { network(); add(personID) }),
		"a device of a person" + byService:                                           as(theIdp, func() { network(); add(personID) }),
		"a device of another person, asked by a person":                              as(person, func() { network(); add(otherPersonID) }),
		"a device of a person, asked by the person who adds another one of its name": as(person, func() {
			network()
			e.Must(t, "person "+personID, "POST", "/nodes/api/devices", map[string]any{"name": "phone", "client": "wireguard", "publicKey": testkit.Key("phone"), "owner": personID, "id": deviceID, "managed": false}, nil)
		}),
		"a device of a person, asked by an admin who adds another one with its id":   as(admin, func() { network(); add(personID) }),
		"a device of another person, asked by a person who adds one for them": func() map[string]any {
			out := as(person, func() { network(); add(otherPersonID) })()
			out["owner"] = otherPersonID
			return out
		},
		"a device that was removed" + byPerson: as(person, func() {
			network()
			add(personID)
			e.Must(t, testkit.Admin, "DELETE", "/nodes/api/devices/"+deviceID, nil, nil)
		}),
		"a device that was removed, asked by its app, which adds another one": as(app, func() {
			network()
			add(personID)
			e.Must(t, testkit.Admin, "DELETE", "/nodes/api/devices/"+deviceID, nil, nil)
		}),
		"as many devices as one person can have, asked by the person": as(person, func() {
			network()
			e.Exec(t, `INSERT INTO device (id, owner, name, public_key, address, managed, created_at, created_by)
				SELECT gen_random_uuid(), $1, 'd' || n, 'key' || n, '100.99.0.0'::inet + n, false, now(), 'test' FROM generate_series(1, 20) n`, personID)
		}),
		"as many devices added within an hour as can be, asked by the person": as(person, func() {
			network()
			e.Exec(t, `INSERT INTO device (id, owner, name, public_key, address, managed, created_at, created_by, removed_at, removed_by, removed_reason, removal_told)
				SELECT gen_random_uuid(), $1, 'd' || n, 'key' || n, '100.99.0.0'::inet + n, false, $2, 'test', $2, 'test', 'removed', true FROM generate_series(1, 40) n`, personID, e.Clock.Now())
		}),
		"a person who was deleted, asked by the person": as(person, func() {
			network()
			if err := e.Nodes.UserDeleted(t.Context(), personID); err != nil {
				t.Fatal(err)
			}
		}),
		"as many devices as there can be, asked by a person": as(person, func() {
			network()
			e.Exec(t, `INSERT INTO device (id, owner, name, public_key, address, managed, created_at, created_by)
				SELECT gen_random_uuid(), 'somebody', 'd' || n, 'key' || n, '100.99.0.0'::inet + n, false, now(), 'test' FROM generate_series(1, 254) n`)
		}),
		"an entrance for devices" + byPerson:                    as(person, open),
		"an entrance for devices" + byAdmin:                     as(admin, open),
		"an entrance for devices" + byService:                   as(theIdp, open),
		"an entrance for devices whose node joined with new keys" + byAdmin: as(admin, func() {
			open()
			e.Join(t, "laptop", "new-laptop")
		}),
		"a node that can be the entrance for devices" + byAdmin: as(admin, fits),
		"devices, asked by an admin with wrong values":          as(admin, network),
		"devices, asked by an agent of the platform":            as(robot, func() { network(); add(personID) }),
		"devices with reported client versions, asked by an agent of the platform": as(robot, func() {
			network()
			e.Must(t, "person "+personID, "POST", "/nodes/api/devices", map[string]any{
				"name": "phone", "client": "qits-app", "clientVersion": "2027.102.140414", "publicKey": testkit.Key("phone"), "owner": personID, "id": deviceID, "managed": true,
			}, nil)
			e.Must(t, "person "+otherPersonID, "POST", "/nodes/api/devices", map[string]any{
				"name": "tablet", "client": "qits-app", "clientVersion": "2027.102.140414", "publicKey": testkit.Key("tablet"), "owner": otherPersonID, "managed": true,
			}, nil)
		}),
		"an entrance for devices, asked by the agent of its node": func() map[string]any {
			open()
			return map[string]any{"agentToken": agent, "device": deviceID}
		},
		"devices, asked without a sign-in": func() map[string]any { network(); return map[string]any{"device": deviceID} },
	}
}
