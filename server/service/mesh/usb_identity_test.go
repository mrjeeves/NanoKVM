package mesh

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUSBReassignmentDoesNotReplaceNewerBinding(t *testing.T) {
	s := &State{}
	if !s.SetAttachedTo("previous-ABCDE", "Previous") {
		t.Fatal("expected initial attachment")
	}
	if !s.setAttachedTo("current-ABCDE", "Current", "previous") {
		t.Fatal("expected reassign from previous host")
	}
	if s.setAttachedTo("another-ABCDE", "Another", "previous") {
		t.Fatal("a stale reassignment replaced the current binding")
	}
	if got := s.AttachedTo(); got != "current-ABCDE" {
		t.Fatalf("attachment = %q", got)
	}
}

func TestUSBReassignmentRequiresFleetAndTargetsTheSender(t *testing.T) {
	f := startFakeDaemon(t)
	b := connectedBridge(t, f)
	if !b.state.TryClaim("oldpc", "") {
		t.Fatal("claim failed")
	}
	b.state.SetAttachedTo("oldpc-ABCDE", "Previous")
	b.mu.Lock()
	b.fleetRoster = map[string]struct{}{"newpc": {}}
	b.mu.Unlock()
	b.state.GrantCecTech("tech", time.Hour)

	move := &KvmControl{Kind: KvmControlKindReassign, Node: "tech", PreviousHost: "oldpc"}
	b.handleKvm("n", "tech", move)
	move.Node = "otherpc"
	b.handleKvm("n", "newpc", move)
	if got := b.state.AttachedTo(); got != "oldpc-ABCDE" {
		t.Fatalf("unauthorized move took effect: %q", got)
	}

	move.Node = "newpc-ABCDE"
	move.Label = "New PC"
	b.handleKvm("n", "newpc", move)
	if got := b.state.AttachedTo(); got != move.Node {
		t.Fatalf("fleet move did not take effect: %q", got)
	}
}

func TestReadUSBIdentity(t *testing.T) {
	const managed = "CEC0123456789ABCDEF0123456789ABCDEF"
	const stock = "0123456789ABCDEF"
	const digest = "b31e0f18f6d822bfafdedc063bdf0e5a73f6c47d2f3419965f1dea342a173fe2"
	root := t.TempDir()
	saved := filepath.Join(root, "saved")
	descriptor := filepath.Join(root, "strings", "0x409", "serialnumber")
	if err := os.MkdirAll(filepath.Dir(descriptor), 0755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, saved, descriptor, udc, want string }{
		{"bound", managed, managed, "controller", digest},
		{"unbound", managed, managed, "", ""},
		{"stock", stock, stock, "controller", ""},
		{"different or overridden", managed, "CECFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF", "controller", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for path, content := range map[string]string{saved: tc.saved, descriptor: tc.descriptor, filepath.Join(root, "UDC"): tc.udc} {
				if err := os.WriteFile(path, []byte(content+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if got := readUSBIdentity(root, saved); got != tc.want {
				t.Fatalf("identity = %q, want %q", got, tc.want)
			}
		})
	}
}
