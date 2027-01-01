package selfupdate

import "testing"

func TestObservedTrayRelease(t *testing.T) {
	u := &HTTPUpdater{trayPath: buildInstalledImage(t, "main.releaseVersion=2.5.5.202612312359599999")}
	if got := u.InstalledTrayVersion(); got != "2.5.5.202612312359599999" {
		t.Fatal(got)
	}
	u.trayPath = buildInstalledImage(t, "main.version=2.5.4")
	if u.InstalledTrayVersion() != "" {
		t.Fatal("reported daemon flag for tray")
	}
}
