package urnettools

import (
	"strings"
	"testing"
)

func TestDnsBackupKey(t *testing.T) {
	for _, value := range []string{"on", "off"} {
		if err := validateControlValue("dns_backup", value); err != nil {
			t.Errorf("%s: %v", value, err)
		}
	}
	if err := validateControlValue("dns_backup", "maybe"); err == nil {
		t.Error("accepted a value that is not on or off")
	}
	// off is a stored value: a clear would turn the backups on again
	if treatsOffAsClear("dns_backup") {
		t.Error("off is sent as a clear")
	}
	dir := t.TempDir()
	p := Provider{StateDir: dir}
	if err := applySetOverride(p, "dns-backup", "off", false); err != nil {
		t.Fatal(err)
	}
	if got, _, found, err := queryControlOverride(p, "dns_backup"); err != nil || !found || got != "off" {
		t.Errorf("queued value = %q (found %t, %v), want off", got, found, err)
	}
	found := false
	for _, line := range setKeyHelps {
		if strings.HasPrefix(strings.TrimSpace(line), "dns-backup ") {
			found = true
			for _, server := range []string{"AliDNS", "DNSPod", "Yandex", "DNS4EU", "AdGuard"} {
				if !strings.Contains(line, server) {
					t.Errorf("the help does not name %s", server)
				}
			}
		}
	}
	if !found {
		t.Error("no help line")
	}
}
