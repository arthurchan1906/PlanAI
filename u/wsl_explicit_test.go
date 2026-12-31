package u

import "testing"

// Explicit local routes use WSLHostAddrExplicit: crossing the WSL boundary to
// the Windows host requires an explicit user opt-in (design §13 step 3).
func TestWSLHostAddrExplicitOptIn(t *testing.T) {
	restore := SetWSL2DetectForTest(func() bool { return true })
	defer restore()

	t.Setenv("AIPMC_WSL_HOST", "")
	t.Setenv("AIPMC_WSL_HOST_FALLBACK", "")
	if got := WSLHostAddrExplicit(); got != "" {
		t.Fatalf("default must not enable WSL host fallback, got %q", got)
	}

	t.Setenv("AIPMC_WSL_HOST", "172.20.0.1")
	if got := WSLHostAddrExplicit(); got != "172.20.0.1" {
		t.Fatalf("explicit AIPMC_WSL_HOST: got %q", got)
	}

	t.Setenv("AIPMC_WSL_HOST_FALLBACK", "0")
	if got := WSLHostAddrExplicit(); got != "" {
		t.Fatalf("kill switch: got %q", got)
	}

	t.Setenv("AIPMC_WSL_HOST_FALLBACK", "1")
	if got := WSLHostAddrExplicit(); got != "172.20.0.1" {
		t.Fatalf("explicit enable value with host: got %q", got)
	}

	t.Setenv("AIPMC_WSL_HOST", "off")
	if got := WSLHostAddrExplicit(); got != "" {
		t.Fatalf("off: got %q", got)
	}

	t.Setenv("AIPMC_WSL_HOST", "")
	t.Setenv("AIPMC_WSL_HOST_FALLBACK", "false")
	if got := WSLHostAddrExplicit(); got != "" {
		t.Fatalf("false: got %q", got)
	}
}
