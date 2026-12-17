package mesh

// Receive the same Host and End packets as an AMS computer. Only the
// managed fleet's closed network can issue a lease. The computer behind
// the KVM never participates in the connection.
import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const managementChannel = "allmystuff/management/v1"
const devicePrefix = "ams-use-"
const deviceLease = 55 * time.Second // AMS renews every 30s

type managedAccess struct {
	Actor       string `json:"actor"`
	Device      string `json:"device"`
	Destination string `json:"destination"`
	Session     string `json:"session"`
}

type managerRequest struct {
	Kind  string `json:"kind"`
	Nonce string `json:"nonce"`
	Body  struct {
		Kind    string        `json:"kind"`
		Access  managedAccess `json:"access"`
		Issuer  string        `json:"issuer"`
		Session string        `json:"session"`
	} `json:"body"`
}

type deviceSession struct {
	access         managedAccess
	signer, issuer string
	until          time.Time
	timer          *time.Timer
}

// b.mu protects the live sessions, deadlines and the bounded receive queue.
// membershipMu serializes joins and removals with the other network edits.
type managerState struct {
	live   map[string]*deviceSession // keyed by private network id
	recent map[string]time.Time
	queue  []ChannelInbound
}

func managerID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(id)
	return err == nil && !strings.ContainsAny(id, "\r\n")
}

func managedRoom(id string) bool {
	return strings.HasPrefix(id, devicePrefix) && managerID(id[len(devicePrefix):])
}

func deviceRoom(session string) string {
	sum := sha256.Sum256([]byte(devicePrefix + session))
	return devicePrefix + base64.RawURLEncoding.EncodeToString(sum[:24])
}

func deviceKey(id string) bool {
	if len(id) != 52 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return false
		}
	}
	return true
}

func managementFleet(key string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte("AMS fleet display v1\x00"+key)))
}

type fleetState struct {
	Network string            `json:"network_id"`
	Kind    string            `json:"kind"`
	Roles   map[string]string `json:"roles"`
}

func (s fleetState) permits(key, local, signer, issuer string, a managedAccess) bool {
	if key == "" || s.Network != DeriveFleetNetworkID(key) || s.Kind != "closed" ||
		!managerID(a.Session) || !deviceKey(a.Actor) || !deviceKey(a.Device) ||
		!deviceKey(signer) || !deviceKey(issuer) || a.Device != local || a.Actor == local ||
		a.Destination != managementFleet(key) {
		return false
	}
	roles := make(map[string]string, len(s.Roles))
	for id, role := range s.Roles {
		pk := pubkeyPart(id)
		if _, exists := roles[pk]; exists {
			return false
		}
		roles[pk] = role
	}
	return roles[local] == "member" && roles[issuer] == "owner" && (roles[signer] == "owner" || roles[signer] == "controller")
}

// The same signer may renew the same binding. Closed sessions stay closed
// through the replay window, even when the final renewal was in flight.
func (s *managerState) remember(id string, now time.Time) bool {
	if s.recent == nil {
		s.recent = make(map[string]time.Time)
	}
	for key, until := range s.recent {
		if !now.Before(until) {
			delete(s.recent, key)
		}
	}
	if _, duplicate := s.recent[id]; duplicate || len(s.recent) >= 1024 {
		return false
	}
	s.recent[id] = now.Add(3 * time.Minute)
	return true
}

func (b *Bridge) managerActive(network, peer string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	session := b.managers.live[network]
	return session != nil && session.access.Actor == pubkeyPart(peer) && time.Now().Before(session.until)
}

func (b *Bridge) managedPeer(peer string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, session := range b.managers.live {
		if session.access.Actor == pubkeyPart(peer) && time.Now().Before(session.until) {
			return true
		}
	}
	return false
}

// Daemon requests must be made off the subscribed event reader. Preserve
// arrival order, including End arriving during a slow first join.
func (b *Bridge) enqueueManagement(ci ChannelInbound) {
	if len(ci.Payload) > 2048 || !b.isFleetMesh(ci.Network) {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.running || len(b.managers.queue) >= 16 {
		return
	}
	b.managers.queue = append(b.managers.queue, ci)
	if len(b.managers.queue) == 1 {
		go b.drainManagement(b.ctl)
	}
}

func (b *Bridge) drainManagement(ctl *Socket) {
	for {
		b.mu.Lock()
		if ctl != b.ctl || !b.running || len(b.managers.queue) == 0 {
			b.mu.Unlock()
			return
		}
		ci := b.managers.queue[0]
		b.mu.Unlock()
		b.membershipMu.Lock()
		b.handleManagerRequest(ctl, ci)
		b.membershipMu.Unlock()
		b.mu.Lock()
		if ctl != b.ctl || len(b.managers.queue) == 0 {
			b.mu.Unlock()
			return
		}
		b.managers.queue = b.managers.queue[1:]
		b.mu.Unlock()
	}
}

func (b *Bridge) handleManagerRequest(ctl *Socket, ci ChannelInbound) {
	var req managerRequest
	dec := json.NewDecoder(bytes.NewReader(ci.Payload))
	dec.DisallowUnknownFields()
	if ctl == nil || !b.isFleetMesh(ci.Network) || dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF ||
		req.Kind != "ask" || !managerID(req.Nonce) {
		return
	}
	b.mu.Lock()
	ok := b.running && ctl == b.ctl && b.managers.remember(req.Nonce, time.Now())
	b.mu.Unlock()
	if !ok {
		return
	}
	signer := pubkeyPart(ci.From)
	switch req.Body.Kind {
	case "host":
		ok = b.hostManager(ctl, ci.Network, signer, req.Body.Issuer, req.Body.Access)
	case "end":
		if !managerID(req.Body.Session) {
			return
		}
		ok = b.endManager(deviceRoom(req.Body.Session), signer)
	default:
		return
	}
	result := map[string]any{"Ok": nil}
	if !ok {
		result = map[string]any{"Err": "KVM access refused. Check the managed fleet and signer."}
	}
	_ = ctl.ChannelSendTo(ci.Network, managementChannel, ci.From, map[string]any{"kind": "reply", "nonce": req.Nonce, "result": result})
}

func (b *Bridge) hostManager(ctl *Socket, network, signer, issuer string, a managedAccess) bool {
	key := b.state.FleetKey()
	if key == "" || network != DeriveFleetNetworkID(key) || !managerID(a.Session) {
		return false
	}
	room := deviceRoom(a.Session)
	b.mu.Lock()
	local := pubkeyPart(b.nodeID)
	old := b.managers.live[room]
	ok := old == nil && len(b.managers.live) < 16 || old != nil && old.signer == signer && old.issuer == issuer && old.access == a && time.Now().Before(old.until)
	b.mu.Unlock()
	if !ok {
		return false
	}
	// Query MyOwnMesh's signed governance state on every issue and renewal.
	// A cached list of peer names or mere membership cannot prove a role.
	rsp, err := ctl.request(request{"op": "governance_state", "network": network})
	var data struct {
		State fleetState `json:"state"`
	}
	if err != nil || json.Unmarshal(rsp.Data, &data) != nil || !data.State.permits(key, local, signer, issuer, a) {
		if old != nil {
			b.endManager(room, signer)
		}
		return false
	}
	if old == nil {
		b.mu.Lock()
		fresh := b.managers.remember(room, time.Now())
		b.mu.Unlock()
		if !fresh {
			return false
		}
		cfg := map[string]any{"id": room, "network_id": room, "label": "Managed device session", "kind": "silent", "auto_approve": true,
			"signaling": map[string]any{"strategy": "nostr", "mdns": true}}
		if b.networkAdd(cfg) != nil {
			return false
		}
		if b.joinPlanes(room) != nil {
			_ = b.networkRemove(room)
			return false
		}
	}
	b.mu.Lock()
	if !b.running || ctl != b.ctl || b.state.FleetKey() != key || b.managers.live[room] != old || old != nil && !time.Now().Before(old.until) {
		b.mu.Unlock()
		if old == nil {
			_ = b.networkRemove(room)
		}
		return false
	}
	if b.managers.live == nil {
		b.managers.live = make(map[string]*deviceSession)
	}
	if old != nil {
		old.timer.Stop()
	}
	lease := &deviceSession{access: a, signer: signer, issuer: issuer, until: time.Now().Add(deviceLease)}
	b.managers.live[room] = lease
	lease.timer = time.AfterFunc(deviceLease, func() {
		// Cut active traffic at the deadline, even if the daemon is
		// stalled on another membership operation.
		if !b.revokeManager(room, signer, lease) {
			return
		}
		b.membershipMu.Lock()
		defer b.membershipMu.Unlock()
		_ = ctl.NetworkRemove(room, true)
	})
	b.mu.Unlock()
	return true
}

// Caller holds membershipMu. Never tear down an independent owner, support
// or second management session belonging to the same authenticated peer.
func (b *Bridge) endManager(room, signer string) bool {
	if !b.revokeManager(room, signer, nil) {
		return false
	}
	_ = b.networkRemove(room)
	return true
}

func (b *Bridge) revokeManager(room, signer string, expected *deviceSession) bool {
	b.mu.Lock()
	s := b.managers.live[room]
	if s == nil || s.signer != signer || (expected != nil && s != expected) {
		b.mu.Unlock()
		return false
	}
	delete(b.managers.live, room)
	delete(b.greetedAt, room)
	s.timer.Stop()
	b.managers.recent[room] = time.Now().Add(3 * time.Minute)
	b.mu.Unlock()
	b.evictTech(s.access.Actor)
	return true
}

func (b *Bridge) clearManagersLocked() []string {
	var peers []string
	for room, s := range b.managers.live {
		s.timer.Stop()
		delete(b.greetedAt, room)
		peers = append(peers, s.access.Actor)
		b.managers.recent[room] = time.Now().Add(3 * time.Minute)
	}
	b.managers.live = nil
	b.managers.queue = nil
	return peers
}

// A Site is a transport, not an administrative login. Recheck every
// request, including requests on a keepalive connection. Ordinary owner
// and co-fleet requests still follow the existing administrative path.
func (b *Bridge) allowSiteRequest(peer string, r *http.Request) bool {
	if b.senderMayApproveSupport(peer) {
		return true
	}
	if !b.senderMayControl(peer) {
		return false
	}
	return consoleRequest(r)
}

func consoleRequest(r *http.Request) bool {
	path := r.URL.Path
	if strings.Contains(path, "..") || strings.ContainsAny(path, "\\\x00") || r.URL.RawPath != "" {
		return false
	}
	switch r.Method {
	case "GET":
		switch path {
		case "/", "/index.html", "/favicon.ico", "/api/application/version", "/api/mesh/host-power",
			"/api/vm/info", "/api/vm/hardware", "/api/vm/gpio", "/api/vm/finger-robot", "/api/storage/image/mounted",
			"/api/storage/download/image/enabled", "/api/storage/remote-media/enabled", "/api/storage/remote-media", "/api/storage/remote-media/session/next":
			return true
		}
		return strings.HasPrefix(path, "/assets/")
	case "POST":
		switch path {
		case "/api/vm/gpio", "/api/vm/finger-robot/press", "/api/vm/finger-robot/release",
			"/api/storage/remote-media/direct", "/api/storage/remote-media/session", "/api/storage/remote-media/session/reply":
			return true
		case "/api/storage/image/mount":
			// AMS ejects by sending an empty filename. Do not allow selecting
			// arbitrary local files or forwarding an ambiguous second value.
			if r.Body == nil || r.URL.RawQuery != "" {
				return false
			}
			var req struct {
				File *string `json:"file"`
			}
			raw, err := io.ReadAll(io.LimitReader(r.Body, 1025))
			_ = r.Body.Close()
			if err != nil || len(raw) > 1024 || json.Unmarshal(raw, &req) != nil || req.File == nil || *req.File != "" {
				return false
			}
			const eject = "{\"file\":\"\",\"cdrom\":false,\"readOnly\":false}"
			r.Body = io.NopCloser(strings.NewReader(eject))
			r.Header.Set("Content-Type", "application/json")
			r.ContentLength = int64(len(eject))
			return true
		}
	case "DELETE":
		return path == "/api/storage/remote-media/session"
	}
	return false
}
