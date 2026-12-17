package mesh

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Wire values shared with AMS mesh::management::access. The attached
// computer has no transport or role in this test.
const testSession = "0123456789abcdef0123456789abcdef"
const testRoom = "ams-use-izstyEf-nSl4HGAPrjVV0_OSnPnKJkn9"
const testDestination = "435b91653b52e7472304f9e7d0abb64e850fedcd6f3f127e6a13a3c30f5a4b5e"

func managementSetup(t *testing.T) (*Bridge, *fakeDaemon, managedAccess, string, string) {
	t.Helper()
	f := startFakeDaemon(t)
	b := connectedBridge(t, f)
	owner, signer := strings.Repeat("o", 52), strings.Repeat("s", 52)
	b.nodeID = strings.Repeat("b", 52)
	b.state.TryClaim(owner, "owner")
	b.state.AdoptFleetKey("firmware-test", "Fleet", nil)
	b.state.SetAttachedTo(strings.Repeat("p", 52), "Powered off")
	a := managedAccess{Actor: strings.Repeat("a", 52), Device: b.nodeID, Destination: testDestination, Session: testSession}
	roles := map[string]string{owner: "owner", signer: "controller", b.nodeID: "member"}
	net := DeriveFleetNetworkID("firmware-test")
	if err := b.joinPlanes(net); err != nil {
		t.Fatal(err)
	}
	setTestRoles(t, f, net, roles)
	t.Cleanup(func() { b.mu.Lock(); b.clearManagersLocked(); b.mu.Unlock() })
	return b, f, a, owner, signer
}

func setTestRoles(t *testing.T, f *fakeDaemon, network string, roles map[string]string) {
	t.Helper()
	reply, err := json.Marshal(map[string]any{"ok": true, "data": map[string]any{"state": fleetState{network, "closed", roles}}})
	if err != nil {
		t.Fatal(err)
	}
	f.respondWith("governance_state", string(reply))
}

func managedAsk(signer, nonce string, body map[string]any) ChannelInbound {
	payload, _ := json.Marshal(map[string]any{"kind": "ask", "nonce": strings.Repeat(nonce, 32), "body": body})
	return ChannelInbound{From: signer, Network: DeriveFleetNetworkID("firmware-test"), Channel: managementChannel, Payload: payload}
}

func TestManagerDirectWhilePCIsOffline(t *testing.T) {
	b, f, a, owner, signer := managementSetup(t)
	host := map[string]any{"kind": "host", "issuer": owner, "access": a}
	req := managedAsk(signer, "n", host)
	if !subscribedChannels(f)[req.Network][managementChannel] {
		t.Fatal("missing management subscription on the closed fleet")
	}
	b.onChannelInbound(req)
	waitFor(t, "direct Host response", func() bool { return len(f.requests("channel_send_to")) > 0 })
	reply := lastRequest(f, "channel_send_to")
	pkt := reply["payload"].(map[string]any)
	if reply["peer"] != signer || reply["channel"] != managementChannel || reply["network"] != req.Network || pkt["nonce"] != strings.Repeat("n", 32) || pkt["kind"] != "reply" {
		t.Fatalf("wrong reply %v", reply)
	}
	if _, ok := pkt["result"].(map[string]any)["Ok"]; !ok {
		t.Fatalf("host refused: %v", pkt)
	}
	if !joinedNetworks(f)[testRoom] || !b.managerActive(testRoom, a.Actor) || !b.senderMayControl(a.Actor) || b.senderMayApproveSupport(a.Actor) {
		t.Fatal("wrong room or scope")
	}
	for _, id := range b.networksSnapshot() {
		if id == testRoom {
			t.Fatal("private session exposed as membership")
		}
	}
	if b.managerActive(testRoom, signer) || b.managerActive("another", a.Actor) {
		t.Fatal("wrong peer or room")
	}
	subs := subscribedChannels(f)[testRoom]
	if len(subs) != 3 || !subs[ChannelControl] || !subs[ChannelMedia] || !subs[ChannelPresence] {
		t.Fatal(subs)
	}
	b.handleManagerRequest(b.ctl, req)
	if len(f.requests("channel_send_to")) != 1 {
		t.Fatal("duplicate request")
	}
	b.handleManagerRequest(b.ctl, managedAsk(signer, "u", host))
	if len(f.requests("network_add")) != 1 || len(f.requests("governance_state")) != 2 {
		t.Fatal("renewal skipped signed check or joined twice")
	}
	end := map[string]any{"kind": "end", "session": testSession}
	b.handleManagerRequest(b.ctl, managedAsk(owner, "v", end))
	if !b.senderMayControl(a.Actor) {
		t.Fatal("wrong signer closed lease")
	}
	b.handleManagerRequest(b.ctl, managedAsk(signer, "w", end))
	if b.senderMayControl(a.Actor) || len(f.requests("network_remove")) != 1 {
		t.Fatal("End did not revoke")
	}
	b.handleManagerRequest(b.ctl, managedAsk(signer, "x", host))
	if b.senderMayControl(a.Actor) {
		t.Fatal("late renewal reopened closed session")
	}
}

func TestManagerRequiresSignedRoleAndFleet(t *testing.T) {
	b, f, a, owner, signer := managementSetup(t)
	net := DeriveFleetNetworkID("firmware-test")
	roles := map[string]string{b.nodeID: "member", owner: "owner", signer: "controller"}
	state := fleetState{net, "closed", roles}
	check := func() bool { return state.permits("firmware-test", b.nodeID, signer, owner, a) }
	if !check() || !state.permits("firmware-test", b.nodeID, owner, owner, a) {
		t.Fatal("valid owner and manager")
	}
	for _, id := range []string{signer, owner, b.nodeID} {
		saved := roles[id]
		delete(roles, id)
		if check() {
			t.Fatal("missing role")
		}
		roles[id] = saved
	}
	roles[signer] = "member"
	if check() {
		t.Fatal("ordinary member authorized")
	}
	roles[signer] = "controller"
	roles[owner] = "controller"
	if check() {
		t.Fatal("demoted owner authorized")
	}
	roles[owner] = "owner"
	state.Kind = "open"
	if check() {
		t.Fatal("wrong mesh kind")
	}
	state.Kind = "closed"
	other := a
	other.Destination = strings.Repeat("e", 64)
	if state.permits("firmware-test", b.nodeID, signer, owner, other) || state.permits("firmware-test", owner, signer, owner, a) {
		t.Fatal("wrong destination")
	}
	req := managedAsk(signer, "y", map[string]any{"kind": "host", "issuer": owner, "access": a})
	req.Network = "other"
	b.handleManagerRequest(b.ctl, req)
	if len(f.requests("governance_state")) != 0 || b.senderMayControl(a.Actor) {
		t.Fatal("Host over another mesh")
	}
	if !b.hostManager(b.ctl, net, signer, owner, a) {
		t.Fatal("start")
	}
	other = a
	other.Actor = strings.Repeat("x", 52)
	if b.hostManager(b.ctl, net, signer, owner, other) || b.hostManager(b.ctl, net, owner, owner, a) {
		t.Fatal("retargeted session")
	}
	delete(roles, signer)
	setTestRoles(t, f, net, roles)
	if b.hostManager(b.ctl, net, signer, owner, a) || b.senderMayControl(a.Actor) {
		t.Fatal("failed renewal kept access")
	}
}

func TestManagerPowerAndRouteLifetime(t *testing.T) {
	b, f, a, owner, signer := managementSetup(t)
	b.sites = newSiteHost(nil, 80, b.sendSiteFrame)
	network := DeriveFleetNetworkID("firmware-test")
	if !b.hostManager(b.ctl, network, signer, owner, a) {
		t.Fatal("start")
	}
	// A previous public greeting must not hide the new private endpoint.
	b.greetPeer("public", a.Actor)
	b.greetPeer(testRoom, a.Actor)
	b.greetPeer(testRoom, a.Actor)
	before := len(f.requests("channel_send_to"))
	if before != 2 {
		t.Fatalf("greeting count %d", before)
	}
	b.handleKvm(testRoom, a.Actor, &KvmControl{Kind: KvmControlKindRequestHostPower})
	b.handleKvm("public", strings.Repeat("x", 52), &KvmControl{Kind: KvmControlKindRequestHostPower})
	reply := lastRequest(f, "channel_send_to")
	if len(f.requests("channel_send_to")) != before+1 || reply["channel"] != ChannelPresence || reply["peer"] != a.Actor || reply["network"] != testRoom {
		t.Fatal("wrong host power recipient")
	}

	b.sites.markRouteActive("site", testRoom, a.Actor)
	b.inputRoute, b.inputPeer = "input", a.Actor
	b.display = &displaySession{routeID: "video", peer: a.Actor, cancel: make(chan struct{})}
	stopped := b.display.cancel
	for _, id := range []string{"", "input", "site", "video"} {
		b.handleRoute("public", "unrelated", &RouteControl{Kind: RouteControlKindTeardown, RouteID: id})
	}
	if _, ok := b.sites.routePeer("site"); !ok || b.inputPeer != a.Actor || b.display == nil {
		t.Fatal("another peer closed a route")
	}
	previous := b.managers.live[testRoom]
	if !b.hostManager(b.ctl, network, signer, owner, a) || b.revokeManager(testRoom, signer, previous) {
		t.Fatal("old timer revoked renewal")
	}
	if !b.revokeManager(testRoom, signer, b.managers.live[testRoom]) {
		t.Fatal("revoke")
	}
	if _, ok := b.sites.routePeer("site"); ok || b.inputPeer != "" || b.display != nil {
		t.Fatal("route survived revocation")
	}
	select {
	case <-stopped:
	default:
		t.Fatal("screen still running")
	}
}

func TestManagerConsoleIsNotAdministration(t *testing.T) {
	b, _, a, owner, signer := managementSetup(t)
	if !b.hostManager(b.ctl, DeriveFleetNetworkID("firmware-test"), signer, owner, a) {
		t.Fatal("start")
	}
	pc := b.state.AttachedTo()
	b.handleKvm(testRoom, a.Actor, &KvmControl{Kind: KvmControlKindDetach})
	b.handleOwnership(testRoom, a.Actor, &OwnershipControl{Kind: OwnershipKindFleetKey, Key: "replacement"})
	if b.state.AttachedTo() != pc || b.state.FleetKey() != "firmware-test" {
		t.Fatal("persistent mutation")
	}
	for _, test := range []struct {
		method, path, body string
		allowed            bool
	}{
		{"GET", "/api/mesh/host-power", "", true}, {"POST", "/api/vm/gpio", "", true},
		{"POST", "/api/vm/finger-robot/press", "", true}, {"GET", "/api/storage/remote-media", "", true},
		{"POST", "/api/storage/image/mount", `{"file":""}`, true},
		{"POST", "/api/storage/image/mount", `{"file":"/etc/passwd"}`, false},
		{"GET", "/api/vm/terminal", "", false}, {"POST", "/api/application/update", "", false},
		{"POST", "/api/network/wifi/connect", "", false}, {"POST", "/api/mesh/help", "", false},
		{"GET", "/assets/../api/vm/terminal", "", false},
	} {
		r := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
		if got := b.allowSiteRequest(a.Actor, r); got != test.allowed {
			t.Errorf("%s %s got %v", test.method, test.path, got)
		}
		if !b.allowSiteRequest(owner, r) {
			t.Fatal("owner lost authority")
		}
	}
	b.mu.Lock()
	b.managers.live[testRoom].until = time.Now().Add(-time.Second)
	b.mu.Unlock()
	if b.managerActive(testRoom, a.Actor) || b.senderMayControl(a.Actor) || b.allowSiteRequest(a.Actor, httptest.NewRequest("GET", "/api/mesh/host-power", nil)) {
		t.Fatal("expired lease still accepted")
	}
}
