package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// ofPerson is the credential of a person who signed in, at the browser too. That of their Git is another one, for the git host alone,
// and agents, desks, runners and services have none.
const ofPerson = "cli"

// ofIdp is the client of qits-idp, after the environment.
const ofIdp = "-qits-idp-goservice"

// isIdp says whether claims are of the token that qits-idp has for itself, and that of nobody it acts for.
func (d Deps) isIdp(claims *auth.Claims) bool {
	client := d.Environment + ofIdp
	return d.Environment != "" && claims.Subject == client && len(claims.Act) == 0 && claims.HasRole(auth.RoleSystem) && claims.HasRole("clients/"+client)
}

// owner is the caller of an operation about devices. A person needs no role.
func (d Deps) owner(ctx context.Context) nodes.Caller {
	claims := auth.ClaimsFrom(ctx)
	person := claims.CredentialType == ofPerson && claims.ContextKind == ""
	idp := d.isIdp(claims)
	return nodes.Caller{
		Subject:   claims.Subject,
		Phone:     claimOf(claims, "peer_id"),
		Person:    person,
		Service:   !person && claims.HasRole(auth.RoleSystem),
		Admin:     idp || slices.ContainsFunc(writers, claims.HasRole),
		ForOthers: idp,
	}
}

// claimOf is a text in a token that auth.Claims does not have, "" for none.
func claimOf(claims *auth.Claims, name string) string {
	parts := strings.Split(claims.Raw, ".") // checked by the gate already
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	var all map[string]any
	if err != nil || json.Unmarshal(raw, &all) != nil {
		return ""
	}
	text, _ := all[name].(string)
	return text
}

func (d Deps) ListDevices(ctx context.Context, call apigen.ListDevicesCall) (apigen.ListDevicesAnswer, error) {
	removed, err := call.Removed()
	var list apigen.DeviceList
	if err != nil {
		err = nodes.Invalid("removed is true or false")
	} else {
		list, err = d.Nodes.Devices(ctx, d.owner(ctx), call.Owner(), removed != nil && *removed)
	}
	if err != nil {
		return refused(err, problems[apigen.ListDevicesAnswer]{400: apigen.ListDevices400, 403: apigen.ListDevices403})
	}
	return apigen.ListDevices200(list), nil
}

func (d Deps) CreateDevice(ctx context.Context, call apigen.CreateDeviceCall) (apigen.CreateDeviceAnswer, error) {
	body, err := call.Body(maxBody)
	var device apigen.Device
	made := false
	if err != nil {
		err = unreadable(err)
	} else {
		device, made, err = d.Nodes.AddDevice(ctx, d.owner(ctx), body)
	}
	if err != nil {
		return refused(err, problems[apigen.CreateDeviceAnswer]{
			400: apigen.CreateDevice400, 403: apigen.CreateDevice403, 409: apigen.CreateDevice409, 429: apigen.CreateDevice429, 503: apigen.CreateDevice503})
	}
	if !made {
		return apigen.CreateDevice200(device), nil
	}
	return apigen.CreateDevice201(device), nil
}

func (d Deps) GetDevice(ctx context.Context, call apigen.GetDeviceCall) (apigen.GetDeviceAnswer, error) {
	device, err := d.Nodes.Device(ctx, d.owner(ctx), call.Device())
	if err != nil {
		return refused(err, problems[apigen.GetDeviceAnswer]{403: apigen.GetDevice403, 404: apigen.GetDevice404})
	}
	return apigen.GetDevice200(device), nil
}

func (d Deps) RemoveDevice(ctx context.Context, call apigen.RemoveDeviceCall) (apigen.RemoveDeviceAnswer, error) {
	device, err := d.Nodes.RemoveDevice(ctx, d.owner(ctx), call.Device())
	if err != nil {
		return refused(err, problems[apigen.RemoveDeviceAnswer]{403: apigen.RemoveDevice403, 404: apigen.RemoveDevice404})
	}
	return apigen.RemoveDevice200(device), nil
}

func (d Deps) PutDeviceClientVersion(ctx context.Context, call apigen.PutDeviceClientVersionCall) (apigen.PutDeviceClientVersionAnswer, error) {
	body, err := call.Body(maxBody)
	var device apigen.Device
	if err != nil {
		err = unreadable(err)
	} else {
		device, err = d.Nodes.SetDeviceClientVersion(ctx, d.owner(ctx), call.Device(), body.ClientVersion)
	}
	if err != nil {
		return refused(err, problems[apigen.PutDeviceClientVersionAnswer]{
			400: apigen.PutDeviceClientVersion400, 403: apigen.PutDeviceClientVersion403,
			404: apigen.PutDeviceClientVersion404, 409: apigen.PutDeviceClientVersion409})
	}
	return apigen.PutDeviceClientVersion200(device), nil
}

func (d Deps) ListDeviceClientVersions(ctx context.Context, _ apigen.ListDeviceClientVersionsCall) (none apigen.ListDeviceClientVersionsAnswer, _ error) {
	versions, err := d.Nodes.DeviceClientVersions(ctx)
	if err != nil {
		return none, err
	}
	return apigen.ListDeviceClientVersions200(versions), nil
}

func (d Deps) GetDeviceConnection(ctx context.Context, call apigen.GetDeviceConnectionCall) (apigen.GetDeviceConnectionAnswer, error) {
	connection, err := d.Nodes.Connection(ctx, d.owner(ctx), call.Device())
	if err != nil {
		return refused(err, problems[apigen.GetDeviceConnectionAnswer]{
			403: apigen.GetDeviceConnection403, 404: apigen.GetDeviceConnection404, 409: apigen.GetDeviceConnection409})
	}
	return apigen.GetDeviceConnection200(connection), nil
}

func (d Deps) GetDeviceEntrance(ctx context.Context, _ apigen.GetDeviceEntranceCall) (none apigen.GetDeviceEntranceAnswer, _ error) {
	entrance, err := d.Nodes.Entrance(ctx)
	if err != nil {
		return none, err
	}
	return apigen.GetDeviceEntrance200(entrance), nil
}

func (d Deps) PutDeviceEntrance(ctx context.Context, call apigen.PutDeviceEntranceCall) (apigen.PutDeviceEntranceAnswer, error) {
	body, err := call.Body(maxBody)
	var entrance apigen.DeviceEntrance
	switch {
	case err != nil:
		err = unreadable(err)
	case body.Node == "":
		err = nodes.Invalid("node is missing")
	default:
		entrance, err = d.Nodes.OpenEntrance(ctx, body.Node, by(ctx))
	}
	if err != nil {
		return refused(err, problems[apigen.PutDeviceEntranceAnswer]{
			400: apigen.PutDeviceEntrance400, 404: apigen.PutDeviceEntrance404, 409: apigen.PutDeviceEntrance409})
	}
	return apigen.PutDeviceEntrance200(entrance), nil
}

func (d Deps) DeleteDeviceEntrance(ctx context.Context, _ apigen.DeleteDeviceEntranceCall) (none apigen.DeleteDeviceEntranceAnswer, _ error) {
	if err := d.Nodes.CloseEntrance(ctx, by(ctx)); err != nil {
		return none, err
	}
	return apigen.DeleteDeviceEntrance204(), nil
}
