package mesh

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var managedUSBSerial = regexp.MustCompile(`^CEC[0-9A-F]{32}$`)

// Advertise only a managed serial the current gadget actually exposes.
func readUSBIdentity(gadget, serialFile string) string {
	saved, err := os.ReadFile(serialFile)
	serial := strings.TrimSpace(string(saved))
	if err != nil || !managedUSBSerial.MatchString(serial) {
		return ""
	}
	bound, err := os.ReadFile(filepath.Join(gadget, "UDC"))
	if err != nil || strings.TrimSpace(string(bound)) == "" {
		return ""
	}
	active, err := os.ReadFile(filepath.Join(gadget, "strings", "0x409", "serialnumber"))
	if err != nil || strings.TrimSpace(string(active)) != serial {
		return ""
	}
	digest := sha256.Sum256([]byte(serial))
	return hex.EncodeToString(digest[:])
}
