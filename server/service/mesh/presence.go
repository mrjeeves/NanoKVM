package mesh

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/rand"
	"os"
	"strconv"
	"strings"

	"NanoKVM-Server/config"
)

const virtualMediaMetadata = "/data/.allmystuff-virtual-media.json"

func readVirtualMedia() *VirtualMediaAdvert {
	data, err := os.ReadFile(virtualMediaMetadata)
	if err != nil {
		return nil
	}
	var media VirtualMediaAdvert
	if json.Unmarshal(data, &media) != nil || media.Source == "" || media.File == "" {
		return nil
	}
	return &media
}

// deviceInfo is a CGO-free snapshot of the host's identity + hardware thumbnail.
// We deliberately gather it here (os/proc reads) rather than importing
// server/service/vm, which pulls in CGO/libkvm via config hardware + common.
type deviceInfo struct {
	hostname string
	summary  InventorySummary
}

// gatherDeviceInfo reads hostname and a hardware thumbnail from /proc and /etc.
// Everything is best-effort: a missing file just leaves a field empty.
func gatherDeviceInfo() deviceInfo {
	return deviceInfo{
		hostname: readHostname(),
		summary: InventorySummary{
			OS:          "linux",
			Product:     "NanoKVM",
			Storage:     []StorageSummary{},
			CPU:         readCPUModel(),
			RAMBytes:    readTotalRAMBytes(),
			DeviceCount: 1, // the KVM appliance itself
		},
	}
}

func readHostname() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	if raw, err := os.ReadFile("/etc/hostname"); err == nil {
		return strings.TrimSpace(string(raw))
	}
	return ""
}

func readCPUModel() string {
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		// x86 uses "model name", many ARM/RISC-V kernels use "Hardware",
		// "uarch", or "isa". Take the first informative one.
		for _, key := range []string{"model name", "Hardware", "uarch", "cpu model", "isa"} {
			if strings.HasPrefix(line, key) {
				if i := strings.Index(line, ":"); i >= 0 {
					if v := strings.TrimSpace(line[i+1:]); v != "" {
						return v
					}
				}
			}
		}
	}
	return ""
}

func readTotalRAMBytes() uint64 {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
					return kb * 1024 // MemTotal is in kB
				}
			}
		}
	}
	return 0
}

// webPort returns the port the KVM web UI listens on, per config.
func webPort(conf *config.Config) uint16 {
	if conf.Proto == "https" {
		return uint16(conf.Port.Https)
	}
	return uint16(conf.Port.Http)
}

// webScheme returns the URL scheme AllMyStuff should speak to the TUNNELED web
// UI. It is ALWAYS "http", independent of the device's own LAN proto.
//
// The sites plane is a transparent layer-4 tunnel, and siteHost.serveHTTP serves
// each tunneled connection as plaintext in-process HTTP through the gin engine —
// TLS is never terminated on the tunnel. A viewer opens
// "<scheme>://localhost:<localPort>" against its local end of that tunnel, so
// this must describe what the TUNNEL speaks, not what the device's direct LAN
// listener uses. It used to return "https" when proto=https, which would have
// pointed a browser at TLS against a plaintext proxy; latent here only because
// this model defaults to http, and the exact failure the Pro hit the other way
// round.
//
// What a caller needs for a DIRECT link — the LAN, Wi-Fi or USB address — is a
// different fact, and travels separately: GetInfo reports webScheme/webPort,
// the device's own listener. One field cannot be both.
func webScheme(_ *config.Config) string {
	return "http"
}

// siteID is the SiteAdvert id (and KvmAdvert.web) for our web UI — "tcp:<port>",
// mirroring the scan's ListeningService.id convention.
func siteID(port uint16) string {
	return "tcp:" + strconv.Itoa(int(port))
}

// attachmentLabel is the display label an attached KVM takes: KVM-<target's
// label>, or "" when unattached (callers then use their own default). The
// target's label is resolved LIVE, preferring the attached node's current
// presence label (from the peer-label cache, so the name tracks a rename and
// self-heals a claim/attach that landed before the target's label was known),
// then the label baked at attach time, then a short canonical id as a last
// resort. A bridge method (not a free function) so it can read the cache; used
// by both the presence advert and the daemon identity so the two never
// disagree.
func (b *Bridge) attachmentLabel() string {
	snap := b.state.snapshot()
	if snap.AttachedTo == "" {
		return ""
	}
	target := b.peerLabel(snap.AttachedTo)
	if target == "" {
		target = snap.AttachedLabel
	}
	if target == "" {
		target = pubkeyPart(snap.AttachedTo)
		if len(target) > 10 {
			target = target[:10]
		}
	}
	return "KVM-" + target
}

// buildProfile assembles the presence NodeProfile from device info, config, and
// the current persisted state. nodeID is our daemon device id; version is the
// NanoKVM application version; boot is the random per-run boot id; joiningMesh
// is this device's derived joining mesh; meshes is every network id currently
// joined (fleet included); attachedLabel is the resolved KVM-<target> display
// name ("" when unattached), computed by the bridge so it can consult the live
// peer-label cache.
func buildProfile(nodeID string, conf *config.Config, dev deviceInfo, st *State, version string, boot uint64, joiningMesh string, meshes []string, attachedLabel string) NodeProfile {
	port := webPort(conf)
	id := siteID(port)
	snap := st.snapshot()

	// Display name on the graph: KVM-<attached machine> once attached, else
	// the configured brand name ("CEC-KVM" by default), falling back to
	// hostname then node id if explicitly cleared.
	label := attachedLabel
	if label == "" {
		label = conf.Mesh.Name
	}
	if label == "" {
		label = dev.hostname
	}
	if label == "" {
		label = nodeID
	}

	var owner *string
	var usbID string
	if snap.Owner != "" {
		o := snap.Owner
		owner = &o
		usbID = readUSBIdentity("/sys/kernel/config/usb_gadget/g0", "/etc/nanokvm-usb-serial")
	}

	var attached *string
	if snap.AttachedTo != "" {
		a := snap.AttachedTo
		attached = &a
	}

	return NodeProfile{
		Protocol:     ProtocolVersion,
		Node:         nodeID,
		Label:        label,
		Hostname:     dev.hostname,
		Summary:      dev.summary,
		Capabilities: nativeCapabilities(nodeID),
		Owner:        owner,
		Claimable:    snap.Claimable,
		Boot:         boot,
		Features:     []string{FeatureKVM, FeatureSites, FeatureKvmHostPower},
		Sites: []SiteAdvert{{
			ID:       id,
			Label:    "KVM Web UI",
			Port:     port,
			Scheme:   webScheme(conf),
			Loopback: false,
		}},
		Version:    version,
		FleetID:    fleetDisplayID(snap.FleetKey),
		FleetName:  snap.FleetName,
		FleetOwner: snap.FleetName, // a fleet is named for its owner; track it
		Kvm: &KvmAdvert{
			USBID:        usbID,
			AttachedTo:   attached,
			Web:          id,
			JoiningMesh:  joiningMesh,
			Meshes:       meshes,
			VirtualMedia: readVirtualMedia(),
		},
	}
}

// nativeCapabilities is the KVM's routable capability matrix advertised in
// presence: its captured screen (a display source) and its keyboard/mouse (an
// input sink). The ids are nodeID-scoped (":screen"/":control") and match the
// AllMyStuff golden fixture (contract-fixtures/node_profile_kvm.json). These
// are the signal the console uses to offer display/input routes — the feature
// tags (kvm/sites) stay as-is.
func nativeCapabilities(nodeID string) []Capability {
	return []Capability{
		{
			ID:      nodeID + capSuffixScreen,
			Node:    nodeID,
			Label:   "Captured screen",
			Media:   RouteMediaDisplay,
			Flow:    "source",
			Origin:  "screen",
			Default: false,
		},
		{
			ID:      nodeID + capSuffixControl,
			Node:    nodeID,
			Label:   "Keyboard & mouse",
			Media:   RouteMediaInput,
			Flow:    "sink",
			Origin:  "control",
			Default: false,
		},
	}
}

// newBootID mints a random per-run boot id (never 0, which means "older peer").
func newBootID() uint64 {
	b := rand.Uint64()
	if b == 0 {
		b = 1
	}
	return b
}

// Match AMS Ownership::fleet_display_id. Only for display grouping. Never
// use an advertised ID for trust, roster checks or network admission.
func fleetDisplayID(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("AMS fleet display v1\x00" + key))
	return hex.EncodeToString(sum[:])
}
