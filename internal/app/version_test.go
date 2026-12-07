package app

import "testing"

func TestEffectiveBinaryVersionPrefersInjectedAndStripsParensDevel(t *testing.T) {
	t.Cleanup(func() { SetBuildVersion("") })

	SetBuildVersion("")
	if got := effectiveBinaryVersion(); got == "(devel)" || got == "" {
		t.Fatalf("fallback version must never be empty or \"(devel)\", got %q", got)
	}

	SetBuildVersion("(devel)")
	if got := effectiveBinaryVersion(); got != "devel" {
		t.Fatalf("injected \"(devel)\" must normalize to \"devel\", got %q", got)
	}

	SetBuildVersion("v0.5.70-rc1")
	if got := effectiveBinaryVersion(); got != "v0.5.70-rc1" {
		t.Fatalf("expected injected version \"v0.5.70-rc1\", got %q", got)
	}
}
