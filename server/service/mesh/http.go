package mesh

// GET /api/mesh/status is the read-only snapshot
// behind the web UI's "Mesh" settings tab. Its headline field is JoiningMesh —
// the per-device network a human joins from AllMyStuff to adopt the device —
// which is exactly why it lives in the web UI (and on the OLED): nothing is
// printed on a box.

import (
	"net/http"
	"time"

	"NanoKVM-Server/middleware"
	"NanoKVM-Server/proto"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

// MeshMembership is one mesh the device is currently joined to.
type MeshMembership struct {
	NetworkID string `json:"networkId"`
	// Fleet marks the owner's fleet mesh (governed by the fleet key).
	Fleet bool `json:"fleet"`
	// Joining marks the device's own joining mesh.
	Joining bool `json:"joining"`
}

// MeshStatus is the /api/mesh/status payload.
type MeshStatus struct {
	Enabled bool `json:"enabled"`
	// Connected reports whether the bridge currently holds a live daemon
	// session (JoiningMesh/NodeID are empty until the first connect).
	Connected     bool             `json:"connected"`
	NodeID        string           `json:"nodeId"`
	Label         string           `json:"label"`
	JoiningMesh   string           `json:"joiningMesh"`
	Claimable     bool             `json:"claimable"`
	Owner         string           `json:"owner"`
	FleetName     string           `json:"fleetName"`
	AttachedTo    string           `json:"attachedTo"`
	AttachedLabel string           `json:"attachedLabel"`
	Meshes        []MeshMembership `json:"meshes"`
	// PublicClaims mirrors config.Mesh.PublicClaims — READ-ONLY here by
	// design: the policy is settable only in the device's config file, so
	// no remote system (including a mesh-tunneled browser session) can
	// open the device to public claiming.
	PublicClaims bool `json:"publicClaims"`
	// ClaimCode is the device's current claim code in display form
	// (xxxx-xxxx-…) — the WAN rendezvous secret for AllMyStuff's "Claim a
	// remote device" flow. Populated only while the device is claimable
	// with public claims enabled; empty otherwise.
	ClaimCode string `json:"claimCode,omitempty"`
}

// RegisterRoutes mounts the mesh API. bridge may be nil (mesh disabled in
// config) — the endpoint then reports enabled:false so the web UI can say so
// instead of showing a broken tab.
func RegisterRoutes(r *gin.Engine, bridge *Bridge) {
	api := r.Group("/api/mesh").Use(middleware.CheckToken())
	api.GET("/host-power", func(c *gin.Context) {
		var rsp proto.Response
		var power *KvmHostPower
		if bridge != nil {
			power = bridge.hostPowerSnapshot()
		}
		if power == nil {
			signals := readHostPowerSignals()
			power = &KvmHostPower{On: signals.powered(), Signals: &signals}
		}
		rsp.OkRspWithData(c, power)
	})
	api.GET("/status", func(c *gin.Context) {
		var rsp proto.Response
		if bridge == nil {
			rsp.OkRspWithData(c, MeshStatus{Enabled: false, Meshes: []MeshMembership{}})
			return
		}
		rsp.OkRspWithData(c, bridge.StatusSnapshot())
	})
	// Rotate the claim code. Deliberately the ONLY claim mutation exposed
	// over HTTP: rotation can only invalidate an in-flight code (minting a
	// fresh one), never enable claiming — enabling lives in server.yaml
	// alone.
	api.POST("/claim/code/rotate", func(c *gin.Context) {
		var rsp proto.Response
		if bridge == nil {
			rsp.ErrRsp(c, -1, "mesh disabled")
			return
		}
		bridge.RotateClaimCode()
		rsp.OkRspWithData(c, bridge.StatusSnapshot())
	})

	// Reset the device's mesh ownership back to claim mode — the recovery path
	// for a device still showing claimed when the owner-side unclaim in
	// AllMyStuff never reached it. LOCAL ONLY: rejected over the mesh "sites"
	// tunnel, mirroring the device-local claim policy (a mesh viewer must not be
	// able to reset the box out from under its owner). Runs the same teardown as
	// an owner Release, then reports the now-claimable snapshot.
	api.POST("/unclaim", func(c *gin.Context) {
		var rsp proto.Response
		if bridge == nil {
			rsp.ErrRsp(c, -1, "mesh disabled")
			return
		}
		if middleware.IsMeshAuthed(c.Request) {
			rsp.ErrRsp(c, -1, "reset is only allowed from the local network, not over the mesh")
			return
		}
		bridge.Unclaim()
		rsp.OkRspWithData(c, bridge.StatusSnapshot())
	})

	// Support number, incoming requests and current access.
	api.GET("/help", func(c *gin.Context) {
		var rsp proto.Response
		if bridge == nil {
			rsp.OkRspWithData(c, HelpStatus{Enabled: false})
			return
		}
		status := bridge.HelpStatus()
		status.CanApprove = mayApproveSupport(c, bridge)
		rsp.OkRspWithData(c, status)
	})
	api.POST("/help/arm", supportApprovalGate(bridge), func(c *gin.Context) {
		var rsp proto.Response
		if bridge == nil {
			rsp.ErrRsp(c, -1, "mesh disabled")
			return
		}
		if err := bridge.AuthorizeSupport(); err != nil {
			rsp.ErrRsp(c, -2, err.Error())
			return
		}
		rsp.OkRspWithData(c, bridge.HelpStatus())
	})
	api.POST("/help/approve", supportApprovalGate(bridge), func(c *gin.Context) { handleSupportDecision(c, bridge, true) })
	api.POST("/help/deny", supportApprovalGate(bridge), func(c *gin.Context) { handleSupportDecision(c, bridge, false) })
}

// HelpStatus is the /api/mesh/help payload: pending requests, this device's
// dialable support number, and any live support authorisation.
type HelpStatus struct {
	CanApprove               bool                `json:"canApprove"`
	Enabled                  bool                `json:"enabled"`
	Pending                  []CecSupportRequest `json:"pending"`
	ApprovalRemainingSeconds int64               `json:"approvalRemainingSeconds"`
	SupportID                string              `json:"supportId"`
	// Authorised reports whether a technician currently holds a grant, and
	// ExpiresAt is the unix second the longest-running one runs out. Together
	// they let a viewer show what access is outstanding and how much of it is
	// left, rather than presenting "someone may be connected" as an open-ended
	// state.
	//
	// ExpiresAt is 0 when no grant is held — and ALSO when one is held that the
	// device can't yet put a time on, which happens on a no-RTC box whose clock
	// hasn't been set (see state.go). So read Authorised for whether access is
	// live and ExpiresAt only for how long is left: authorised with a 0 expiry
	// means "live, deadline not yet knowable", which a viewer should show as
	// authorised without a countdown rather than as no access at all.
	Authorised bool  `json:"authorised"`
	ExpiresAt  int64 `json:"expiresAt,omitempty"`
	// GrantSeconds is the length of the window an approved request grants,
	// so a viewer can say "3 hours" without hardcoding it.
	GrantSeconds int64 `json:"grantSeconds"`
}

// HelpStatus assembles the current support snapshot.
func (b *Bridge) HelpStatus() HelpStatus {
	expires, authorised := b.state.LatestCecGrant(time.Now())
	pending, remaining := b.cecSupportSnapshot(time.Now())
	return HelpStatus{
		CanApprove:               true,
		Enabled:                  true,
		Pending:                  pending,
		ApprovalRemainingSeconds: remaining,
		SupportID:                b.SupportID(),
		Authorised:               authorised,
		ExpiresAt:                unixOrZero(expires),
		GrantSeconds:             int64(cecGrantWindow / time.Second),
	}
}

// unixOrZero renders a deadline for the wire, using 0 (not the epoch) for "no
// deadline" so a viewer can test the field directly.
func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func mayApproveSupport(c *gin.Context, bridge *Bridge) bool {
	if bridge == nil {
		return false
	}
	// CheckToken already validated the local login.
	if !middleware.IsMeshAuthed(c.Request) {
		return true
	}
	peer, _ := c.Request.Context().Value(meshPeerKey{}).(string)
	return bridge.senderMayApproveSupport(peer)
}

func supportApprovalGate(bridge *Bridge) gin.HandlerFunc {
	return func(c *gin.Context) {
		if bridge != nil && !mayApproveSupport(c, bridge) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"code": -1, "msg": "Support approval requires the local login or the KVM owner/fleet."})
			return
		}
		c.Next()
	}
}

// A decision names both authenticated technician and session, so a stale
// browser card cannot approve a different connection attempt.
func handleSupportDecision(c *gin.Context, bridge *Bridge, approve bool) {
	var rsp proto.Response
	if bridge == nil {
		rsp.ErrRsp(c, -1, "mesh disabled")
		return
	}
	var request struct {
		Technician string `json:"technician"`
		SessionID  string `json:"sessionId"`
	}
	if c.ShouldBindJSON(&request) != nil || request.Technician == "" || request.SessionID == "" {
		rsp.ErrRsp(c, -2, "technician and sessionId are required")
		return
	}
	if err := bridge.DecideCecRequest(request.Technician, request.SessionID, approve); err != nil {
		rsp.ErrRsp(c, -2, err.Error())
		return
	}
	rsp.OkRspWithData(c, bridge.HelpStatus())
}

// RotateClaimCode discards the current claim code and, when the device is
// claimable with public claims on, re-establishes the rendezvous under a
// fresh one.
func (b *Bridge) RotateClaimCode() {
	old := b.state.ClaimCode()
	b.state.RotateClaimCode()
	if old == "" {
		return
	}
	b.membershipMu.Lock()
	defer b.membershipMu.Unlock()
	oldNet := claimCodeNetworkID(old)
	if err := b.networkRemove(oldNet); err != nil {
		log.Warnf("mesh: leave rotated claim rendezvous %s: %s", oldNet, err)
	}
	if b.state.Claimable() && b.publicClaimsAllowed() {
		code := b.state.EnsureClaimCode()
		codeNet := claimCodeNetworkID(code)
		cfg := b.networkConfig(codeNet, codeNet, "Remote claiming", b.mesh.Relays, nil, "open", true)
		if err := b.networkAdd(cfg); err != nil {
			log.Warnf("mesh: rejoin claim rendezvous: %s", err)
			return
		}
		if err := b.joinPlanes(codeNet); err != nil {
			log.Warnf("mesh: join planes on %s: %s", codeNet, err)
		}
		log.Infof("mesh: claim code rotated — now %s", formatClaimCode(code))
	}
}

// StatusSnapshot assembles the current MeshStatus.
func (b *Bridge) StatusSnapshot() MeshStatus {
	snap := b.state.snapshot()
	b.mu.Lock()
	nodeID := b.nodeID
	joining := b.joiningMesh
	running := b.running
	b.mu.Unlock()

	fleetNet := ""
	if snap.FleetKey != "" {
		fleetNet = DeriveFleetNetworkID(snap.FleetKey)
	}
	nets := b.networksSnapshot()
	meshes := make([]MeshMembership, 0, len(nets))
	for _, n := range nets {
		meshes = append(meshes, MeshMembership{
			NetworkID: n,
			Fleet:     fleetNet != "" && n == fleetNet,
			Joining:   n == joining,
		})
	}

	claimCode := ""
	if snap.Claimable && b.publicClaimsAllowed() && snap.ClaimCode != "" {
		claimCode = formatClaimCode(snap.ClaimCode)
	}

	return MeshStatus{
		Enabled:       true,
		Connected:     running,
		NodeID:        nodeID,
		Label:         b.currentProfile().Label,
		JoiningMesh:   joining,
		Claimable:     snap.Claimable,
		Owner:         snap.Owner,
		FleetName:     snap.FleetName,
		AttachedTo:    snap.AttachedTo,
		AttachedLabel: snap.AttachedLabel,
		Meshes:        meshes,
		PublicClaims:  b.publicClaimsAllowed(),
		ClaimCode:     claimCode,
	}
}

// Claimed reports whether this device has a recorded owner. Read at startup to
// decide whether the USB network should be brought up for a first claim (see
// service/vm.EnsureUsbNetworkForClaim) — a cheap owner read rather than a whole
// StatusSnapshot, which builds a profile this caller has no use for.
func (b *Bridge) Claimed() bool {
	return b.state.Owner() != ""
}
