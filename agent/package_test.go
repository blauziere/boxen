package agent

import (
	"os"
	"testing"

	boxenconstants "github.com/carlmontanari/boxen/constants"
)

func TestPackageServerAddress(t *testing.T) {
	t.Setenv(boxenconstants.EnvServerPort, "")
	if err := os.Unsetenv(boxenconstants.EnvServerPort); err != nil {
		t.Fatal(err)
	}
	if addr, err := packageServerAddress("localhost"); err != nil || addr != "localhost:10329" {
		t.Fatalf("legacy address: got %q, %v", addr, err)
	}

	t.Setenv(boxenconstants.EnvServerPort, "41231")
	if addr, err := packageServerAddress("::1"); err != nil || addr != "[::1]:41231" {
		t.Fatalf("configured address: got %q, %v", addr, err)
	}

	for _, value := range []string{"", "0", "-1", "65536", "abc"} {
		t.Setenv(boxenconstants.EnvServerPort, value)
		if _, err := packageServerAddress("localhost"); err == nil {
			t.Errorf("accepted invalid port %q", value)
		}
	}
}
