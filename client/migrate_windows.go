package client

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func checkLegacyProcess() error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	var p windows.ProcessEntry32
	p.Size = uint32(unsafe.Sizeof(p))
	for err = windows.Process32First(snapshot, &p); err == nil; err = windows.Process32Next(snapshot, &p) {
		name := windows.UTF16ToString(p.ExeFile[:])
		if strings.EqualFold(name, oldBinary+".exe") || strings.EqualFold(name, oldBinary+"-cli.exe") {
			return errors.New("quit GoFileServer Sync before migrating to KaliumDrive")
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return err
	}
	return nil
}

func replaceLogin(enable func() error) error {
	const base = `Software\Microsoft\Windows\CurrentVersion\`
	run, err := registry.OpenKey(registry.CURRENT_USER, base+"Run", registry.QUERY_VALUE|registry.SET_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer run.Close()
	for _, id := range []string{oldID, oldBinary} {
		cmd, _, err := run.GetStringValue(id)
		if errors.Is(err, registry.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !strings.HasSuffix(strings.ToLower(cmd), oldBinary+`.exe" --mygo-opened-at-login`) {
			continue
		}
		approved, err := registry.OpenKey(registry.CURRENT_USER, base+`Explorer\StartupApproved\Run`, registry.QUERY_VALUE|registry.SET_VALUE)
		if err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
		var state []byte
		if err == nil {
			defer approved.Close()
			state, _, err = approved.GetBinaryValue(id)
			if err != nil && !errors.Is(err, registry.ErrNotExist) {
				return err
			}
		}
		if len(state) == 0 || state[0]&1 == 0 {
			if err := enable(); err != nil {
				return err
			}
		}
		if err := run.DeleteValue(id); err != nil {
			return err
		}
		if len(state) > 0 {
			_ = approved.DeleteValue(id)
		}
	}
	return nil
}

func migrateWebView() error {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		return nil
	}
	from := filepath.Join(base, oldBinary, "WebView2")
	if _, err := os.Stat(from); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := checkLegacyProcess(); err != nil {
		return err
	}
	to := filepath.Join(base, appConfigName, "WebView2")
	if err := os.MkdirAll(filepath.Dir(to), 0700); err != nil {
		return err
	}
	return moveProfile(from, to)
}
