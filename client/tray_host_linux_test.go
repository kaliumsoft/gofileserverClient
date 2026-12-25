package client

import (
	"os"
	"os/exec"
	"testing"
)

// The test runs itself again on a bus of its own, which has no panel: TestMain cuts the user's bus off.
func TestTrayHostOnPrivateBus(t *testing.T) {
	address := os.Getenv("GFS_TEST_BUS")
	if address == "" {
		run, err := exec.LookPath("dbus-run-session")
		if err != nil {
			t.Skip("dbus-run-session is needed for a bus of the test's own")
		}
		out, err := exec.Command(run, "--", "sh", "-c", `GFS_TEST_BUS="$DBUS_SESSION_BUS_ADDRESS" exec "$0" "$@"`,
			os.Args[0], "-test.run=^TestTrayHostOnPrivateBus$").CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
	if !sessionNameHasOwner("org.freedesktop.DBus") {
		t.Error("the bus itself has no owner")
	}
	if trayHostAvailable() {
		t.Error("tray host on a bus without a panel")
	}
}
