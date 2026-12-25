package client

import "testing"

func TestTrayHideSetting(t *testing.T) {
	isolateConfig(t)
	check := func(want bool) {
		t.Helper()
		if on, err := (Service{}).TrayHideEnabled(); err != nil || on != want {
			t.Fatalf("tray hide: %v %v, want %v", on, err, want)
		}
	}
	check(true) // never saved
	for _, want := range []bool{false, true} {
		if err := (Service{}).SetTrayHide(want); err != nil {
			t.Fatal(err)
		}
		check(want)
	}
}

func TestSettingsAreSaved(t *testing.T) {
	isolateConfig(t)
	desktop.Lock()
	parallel, level := desktop.parallel, desktop.cpuLevel
	desktop.Unlock()
	percent := cpuPercent.Load()
	t.Cleanup(func() {
		desktop.Lock()
		desktop.parallel, desktop.cpuLevel = parallel, level
		desktop.Unlock()
		cpuPercent.Store(percent)
	})
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if on, err := loadParallel(); err != nil || !on {
		t.Fatal("default parallel:", on, err)
	}
	if got, err := loadCPULevel(); err != nil || got != "normal" {
		t.Fatal("default CPU level:", got, err)
	}
	check((Service{}).SetParallel(false))
	check((Service{}).SetCPULevel("low"))
	check((Service{}).SaveExclusions("", ""))
	if on, err := loadParallel(); err != nil || on {
		t.Fatal("parallel:", on, err)
	}
	if got, err := loadCPULevel(); err != nil || got != "low" {
		t.Fatal("CPU level:", got, err)
	}
	// Empty rules are a choice: the defaults must not come back.
	if got, err := (Service{}).GlobalExclusions(); err != nil || got != "" {
		t.Fatalf("global exclusions: %q %v", got, err)
	}
}
