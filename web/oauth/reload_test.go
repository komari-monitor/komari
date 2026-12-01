package oauth

// A malformed reload must preserve the active login provider.
import "testing"

func TestInvalidReloadPreservesProvider(t *testing.T) {
	if err := LoadProvider("github", "{}"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Shutdown() })
	before := CurrentProvider()
	if err := LoadProvider("github", "{"); err == nil {
		t.Fatal("invalid configuration accepted")
	}
	if CurrentProvider() != before {
		t.Fatal("active provider replaced")
	}
}
