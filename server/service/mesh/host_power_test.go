package mesh

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHostUSBRequiresConfiguredStateOfTheBoundGadget(t *testing.T) {
	root := t.TempDir()
	binding := filepath.Join(root, "UDC")
	selected := filepath.Join(root, "udc0")
	other := filepath.Join(root, "udc1")
	for _, dir := range []string{selected, other} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put(binding, "udc0\n")
	put(filepath.Join(other, "state"), "configured\n")
	for _, state := range []string{"powered", "addressed", "suspended", "not attached", "configured", "garbage"} {
		put(filepath.Join(selected, "state"), state+"\n")
		want := SignalDisconnected
		if state == "configured" {
			want = SignalConnected
		} else if state == "garbage" {
			want = SignalError
		}
		if got := readHostUSB(binding, root); got != want {
			t.Fatalf("selected UDC in %q returned %v", state, got)
		}
	}
}

func TestHostPowerUsesIndependentInputEvidence(t *testing.T) {
	signals := HostPowerSignals{HDMI: SignalDisconnected, USB: SignalConnected, Sensor: SignalDisconnected}
	if power := signals.powered(); power == nil || !*power {
		t.Fatal("a working USB link did not override an inactive LED")
	}
	signals.USB = SignalDisconnected
	if power := signals.powered(); power == nil || *power {
		t.Fatal("inactive LED did not report power-off")
	}
	signals.Sensor = SignalUnavailable
	if power := signals.powered(); power != nil {
		t.Fatal("no positive evidence with no sensor must be unknown")
	}
	signals.HDMI = SignalConnected
	if power := signals.powered(); power == nil || !*power {
		t.Fatal("active video with no sensor did not report power-on")
	}
}

func TestHostPowerPublishesStableInputsWithoutRequiringAggregateChange(t *testing.T) {
	var monitor hostPowerMonitor
	now := time.Unix(100, 0)
	readings := HostPowerSignals{HDMI: SignalConnected, USB: SignalDisconnected, Sensor: SignalUnavailable}
	tick := func(want bool) {
		t.Helper()
		if got := monitor.observe(now, readings); got != want {
			t.Fatalf("published = %v, want %v (state %+v)", got, want, monitor.status)
		}
		now = now.Add(hostPowerSampleInterval)
	}
	tick(false)
	tick(false)
	tick(false)
	tick(true)
	if monitor.status.On == nil || !*monitor.status.On || monitor.status.Revision != 1 {
		t.Fatalf("initial status = %+v", monitor.status)
	}
	readings.USB = SignalConnected
	// A changing sensor cannot hold up a stable USB connection.
	readings.Sensor = SignalDisconnected
	tick(false)
	readings.Sensor = SignalConnected
	tick(false)
	readings.Sensor = SignalDisconnected
	tick(false)
	readings.Sensor = SignalConnected
	tick(true)
	if monitor.status.Revision != 2 || monitor.status.Signals.USB != SignalConnected || !*monitor.status.On {
		t.Fatalf("USB-only update = %+v", monitor.status)
	}
	readings.HDMI = SignalError
	readings.Sensor = SignalUnavailable
	tick(false)
	tick(false)
	tick(false)
	tick(true)
	tick(false)
	if monitor.status.Revision != 3 || monitor.status.Signals.HDMI != SignalError || !*monitor.status.On {
		t.Fatalf("video error update = %+v", monitor.status)
	}
}

func TestPresencePowerOmissionAndWireShape(t *testing.T) {
	b := testBridge(t)
	off := false
	signals := HostPowerSignals{HDMI: SignalError, USB: SignalDisconnected, Sensor: SignalDisconnected}
	private, err := b.presencePayload(&KvmHostPower{On: &off, Revision: 2, Signals: &signals})
	if err != nil {
		t.Fatal(err)
	}
	var profile NodeProfile
	if err := json.Unmarshal(private, &profile); err != nil {
		t.Fatal(err)
	}
	if !containsStr(profile.Features, FeatureKvmHostPower) {
		t.Errorf("missing host power capability: %v", profile.Features)
	}
	if power := profile.Kvm.HostPower; power == nil || power.On == nil || *power.On || power.Revision != 2 ||
		power.Signals == nil || *power.Signals != signals {
		t.Fatalf("power reading = %+v", power)
	}
	public, err := b.presencePayload(nil)
	if err != nil {
		t.Fatal(err)
	}
	profile = NodeProfile{}
	if err := json.Unmarshal(public, &profile); err != nil {
		t.Fatal(err)
	}
	if profile.Kvm.HostPower != nil {
		t.Fatal("public presence carries a power reading")
	}
}

func TestHostPowerRequestRepliesOnlyToAuthorizedPeer(t *testing.T) {
	daemon := startFakeDaemon(t)
	const owner = "fleet-owner"
	b := newNativeTestBridge(t, daemon, owner)
	signals := HostPowerSignals{HDMI: SignalDisconnected, USB: SignalConnected, Sensor: SignalUnavailable}
	b.mu.Lock()
	b.power.status = &KvmHostPower{On: signals.powered(), Revision: 4, Signals: &signals}
	b.mu.Unlock()
	request, err := DecodeControlMessage(json.RawMessage(`{"t":"kvm","kind":"request_host_power"}`))
	if err != nil {
		t.Fatal(err)
	}
	b.handleControl("private", "stranger", request)
	b.handleControl("private", owner, request)

	sends := daemon.requests("channel_send_to")
	if len(sends) != 1 {
		t.Fatalf("expected only the directed owner reply, got %v", sends)
	}
	reply := sends[0]
	if reply["network"] != "private" || reply["peer"] != owner || reply["channel"] != ChannelPresence {
		t.Fatalf("unexpected reply destination: %v", reply)
	}
	payload, err := json.Marshal(reply["payload"])
	if err != nil {
		t.Fatal(err)
	}
	var profile NodeProfile
	if err := json.Unmarshal(payload, &profile); err != nil {
		t.Fatal(err)
	}
	power := profile.Kvm.HostPower
	if power == nil || power.Revision != 4 || power.Signals == nil || *power.Signals != signals {
		t.Fatalf("reply did not include current readings: %+v", power)
	}
}
