package mesh

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"NanoKVM-Server/config"
)

// Debounce each input separately so a flapping cable cannot hide a stable
// reading on another input.
const (
	hostPowerSampleInterval = 500 * time.Millisecond
	hostPowerStableFor      = 1500 * time.Millisecond
)

type HostPowerSignal string

const (
	SignalConnected    HostPowerSignal = "connected"
	SignalDisconnected HostPowerSignal = "disconnected"
	SignalError        HostPowerSignal = "error"
	SignalUnavailable  HostPowerSignal = "unavailable"
)

type HostPowerSignals struct {
	HDMI   HostPowerSignal `json:"hdmi"`
	USB    HostPowerSignal `json:"usb"`
	Sensor HostPowerSignal `json:"sensor"`
}

func (s HostPowerSignals) powered() *bool {
	if s.HDMI == SignalConnected || s.USB == SignalConnected || s.Sensor == SignalConnected {
		on := true
		return &on
	}
	if s.Sensor == SignalDisconnected {
		on := false
		return &on
	}
	return nil
}

type powerSignalMonitor struct {
	candidate HostPowerSignal
	since     time.Time
	stable    HostPowerSignal
}

func (m *powerSignalMonitor) observe(now time.Time, reading HostPowerSignal) HostPowerSignal {
	if m.candidate != reading {
		m.candidate, m.since = reading, now
	} else if now.Sub(m.since) >= hostPowerStableFor {
		m.stable = reading
	}
	if m.stable == "" {
		return SignalUnavailable
	}
	return m.stable
}

type hostPowerMonitor struct {
	hdmi, usb, sensor powerSignalMonitor
	status            *KvmHostPower
}

func (m *hostPowerMonitor) observe(now time.Time, reading HostPowerSignals) bool {
	signals := HostPowerSignals{
		HDMI:   m.hdmi.observe(now, reading.HDMI),
		USB:    m.usb.observe(now, reading.USB),
		Sensor: m.sensor.observe(now, reading.Sensor),
	}
	if m.hdmi.stable == "" && m.usb.stable == "" && m.sensor.stable == "" {
		return false
	}
	revision := uint64(1)
	if m.status != nil {
		if *m.status.Signals == signals {
			return false
		}
		revision = m.status.Revision + 1
	}
	m.status = &KvmHostPower{On: signals.powered(), Revision: revision, Signals: &signals}
	return true
}

func readHostPowerSignals() HostPowerSignals {
	return HostPowerSignals{
		HDMI:   readHostHDMI(),
		USB:    readHostUSB("/sys/kernel/config/usb_gadget/g0/UDC", "/sys/class/udc"),
		Sensor: readHostSensor(config.GetInstance().Hardware.ReadHostPower),
	}
}

func readSignalFile(path string) (string, HostPowerSignal) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", SignalUnavailable
	}
	if err != nil {
		return "", SignalError
	}
	return strings.TrimSpace(string(data)), ""
}

func readHostUSB(binding, udcClass string) HostPowerSignal {
	controller, status := readSignalFile(binding)
	if status != "" {
		return status
	}
	if controller == "" {
		return SignalDisconnected
	}
	if controller == "." || controller == ".." || filepath.Base(controller) != controller {
		return SignalError
	}
	state, status := readSignalFile(filepath.Join(udcClass, controller, "state"))
	if status != "" {
		return status
	}
	switch state {
	case "configured":
		return SignalConnected
	case "not-attached", "not attached", "attached", "powered", "reconnecting", "unauthenticated",
		"default", "addressed", "suspended":
		return SignalDisconnected
	default:
		return SignalError
	}
}

func readHostHDMI() HostPowerSignal {
	data, status := readSignalFile("/proc/cvitek/vi_dbg")
	if status != "" {
		return status
	}
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == "VIFPS" {
			return videoFPS(fields[2])
		}
	}
	return SignalUnavailable
}

func videoFPS(raw string) HostPowerSignal {
	fps, err := strconv.ParseFloat(raw, 64)
	if err != nil || fps < 0 || math.IsNaN(fps) || math.IsInf(fps, 0) {
		return SignalError
	}
	if fps == 0 {
		return SignalDisconnected
	}
	return SignalConnected
}

func readHostSensor(readLED func() (bool, error)) HostPowerSignal {
	on, err := readLED()
	if errors.Is(err, os.ErrNotExist) {
		return SignalUnavailable
	}
	if err != nil {
		return SignalError
	}
	if on {
		return SignalConnected
	}
	return SignalDisconnected
}

func (b *Bridge) sampleHostPower(now time.Time) bool {
	reading := readHostPowerSignals()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.power.observe(now, reading)
}

func (b *Bridge) hostPowerSnapshot() *KvmHostPower {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.running {
		return nil
	}
	return b.power.status // replaced on change, never mutated in place
}

func (b *Bridge) publishHostPowerChange() {
	payload, err := b.presencePayload(b.hostPowerSnapshot())
	if err != nil {
		return
	}
	b.mu.Lock()
	ctl := b.ctl
	nets := append([]string(nil), b.networks...)
	for id, lease := range b.managers.live {
		if time.Now().Before(lease.until) {
			nets = append(nets, id)
		}
	}
	b.mu.Unlock()
	if ctl == nil {
		return
	}
	// Resolve current routes from the local daemon only when power changes.
	// Send at most once per authorized peer even if they share several meshes.
	sent := make(map[string]bool)
	for _, network := range nets {
		peers, err := ctl.PeersList(network)
		if err != nil {
			continue
		}
		for _, peer := range peers {
			key := pubkeyPart(peer.DeviceID)
			if managedRoom(network) && !b.managerActive(network, peer.DeviceID) {
				continue
			}
			if peer.Status != peerStatusActive || sent[key] || !b.senderMayControl(peer.DeviceID) {
				continue
			}
			if err := ctl.ChannelSendTo(network, ChannelPresence, peer.DeviceID, json.RawMessage(payload)); err == nil {
				sent[key] = true
			}
		}
	}
}
