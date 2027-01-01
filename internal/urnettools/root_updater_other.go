//go:build !linux

package urnettools

// Only systemd has update services.
func repairSystemUpdaters([]Provider) {}
