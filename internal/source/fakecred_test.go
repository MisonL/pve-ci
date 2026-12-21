package source

// fakeCredential returns the synthetic credential shared by the scan and
// redaction tests. It is assembled at runtime because a contiguous literal
// (18 hex-mixed characters) trips GitGuardian's generic high-entropy and
// bearer-token detectors, which raised three false positives against the
// public history on 2026-12-21. CONTRIBUTING asks for runtime-built fixtures
// for exactly this reason; the gitleaks allowlist is the second line of
// defence for older commits.
func fakeCredential() string { return "Ab3Cd4Ef" + "5Gh6Ij7Kl8" }
