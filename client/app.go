package client

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/protocol"
)

type Service struct{}

func (Service) Accounts() ([]Account, error)   { return accounts(context.Background()) }
func (Service) Mappings() ([]Mapping, error)   { return mappings(context.Background()) }
func (Service) Conflicts() ([]Conflict, error) { return conflicts(context.Background()) }
func (Service) AddAccount(server, username, password, alias string) error {
	return saveAccount(context.Background(), "", server, username, password, &alias)
}
func (Service) EditAccount(id, server, username, password, alias string) error {
	if id == "" {
		return fmt.Errorf("account ID required")
	}
	return saveAccount(context.Background(), id, server, username, password, &alias)
}

// SignIn adds an account, or renews the password of account id, in the browser. It returns when that ends.
func (Service) SignIn(id, server, alias string) error {
	ctx, cancel := startSignIn()
	defer cancel()
	return browserSignIn(ctx, id, server, &alias)
}
func (Service) SignInCancel() { cancelSignIn() }
func (Service) SyncFolder(id string) ([]SyncResult, error) {
	if id == "" {
		return nil, fmt.Errorf("mapping ID required")
	}
	return desktop.enqueue(context.Background(), id)
}
func (Service) AddMapping(accountID, remote, local string) error {
	id, err := saveMapping(context.Background(), "", accountID, remote, local)
	if err != nil {
		return err
	}
	// Only the new folder: the others keep their state.
	watchMappingByID(id)
	syncMappingByID(id)
	return nil
}
func (Service) EditMapping(id, accountID, remote, local string) error {
	if id == "" {
		return fmt.Errorf("mapping ID required")
	}
	_, err := saveMapping(context.Background(), id, accountID, remote, local)
	return err
}
func (Service) SetPaused(mappingID string, paused bool) error {
	if err := setPaused(context.Background(), mappingID, paused); err != nil {
		return err
	}
	state := "idle"
	message := "Sync resumed"
	if paused {
		stopRunning(mappingID)
		state = "paused"
		message = "Sync paused"
	}
	update := SyncUpdate{mappingID, state, message}
	desktop.Lock()
	desktop.status[mappingID] = update // keeps the folder listed in Sync activity
	desktop.Unlock()
	emitSyncUpdate(update)
	if !paused {
		watchMappingByID(mappingID)
		syncMappingByID(mappingID)
	}
	return nil
}
func (Service) SyncNow() ([]SyncResult, error) { return desktop.enqueue(context.Background(), "") }
func (Service) OpenLocalFolder(id string) error {
	if id == "" {
		return fmt.Errorf("mapping ID required")
	}
	ms, err := readMappings(context.Background(), id)
	if err != nil {
		return err
	}
	if len(ms) != 1 {
		return fmt.Errorf("sync folder not found")
	}
	path := ms[0].Local
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("not a local directory: %s", path)
	}
	return mygo.Shell.OpenPath(path)
}

func (Service) PickFolder(current string) (string, error) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Title: "Choose local sync folder", DefaultPath: current, Directory: true, CreateDirectories: true})
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[0], nil
}

// StartAtLogin says whether the system starts the app at sign-in. The system keeps this, not settings.db.
func (Service) StartAtLogin() bool { return mygo.App.OpenAtLogin() }

func (Service) SetStartAtLogin(enabled bool) error {
	if err := mygo.App.SetOpenAtLogin(enabled); err != nil {
		return fmt.Errorf("change start at sign-in: %w", err)
	}
	return nil
}

// appConfigName is the config folder name, fixed for every build name.
const appConfigName = "kaliumdrive"

// Run starts the command line when arguments are given, else the desktop app with the pages and the LICENSE file in web.
func Run(web fs.FS) {
	args, dir := takeConfigFlag(os.Args[1:])
	separate := dir != "" // --config starts its own instance on purpose
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			log.Fatal(err)
		}
		dir = filepath.Join(base, appConfigName)
		if err := migrateProfile(base); err != nil {
			if len(args) > 0 {
				log.Fatal(err)
			}
			failStart(dir, err)
			return
		}
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		log.Fatal(err)
	}
	mygo.App.SetPath(mygo.PathUserData, dir)
	if len(args) > 0 {
		if err := runCLI(args); err != nil {
			log.Print(err)
			os.Exit(1)
		}
		return
	}
	// Two instances would sync the same folders. The lock is per app name, not per configuration.
	if !separate && !mygo.App.RequestSingleInstanceLock() {
		return
	}
	if err := protocol.Handle("gfsync", protocol.FileServer(web)); err != nil {
		log.Fatal(err)
	}
	parallel, err := loadParallel()
	if err != nil {
		failStart(dir, err)
	}
	desktop.parallel = parallel
	cpuLevel, err := loadCPULevel()
	if err != nil {
		failStart(dir, err)
	}
	desktop.cpuLevel = cpuLevel
	cpuPercent.Store(int64(cpuLevels[cpuLevel]))
	license, err := fs.ReadFile(web, "LICENSE")
	if err != nil {
		log.Fatal(err)
	}
	licenseText = string(license)
	mygo.Bind(Service{})
	mygo.App.WhenReady(func() {
		// A start at sign-in stays in the tray. startTray shows the window if it gets no icon.
		on, err := Service{}.TrayHideEnabled()
		hidden := mygo.App.WasOpenedAtLogin() && hideToTray(on && err == nil, true, trayHostAvailable(), false)
		win := mygo.NewWindow(mygo.WindowOptions{Title: "KaliumDrive", Width: 900, Height: 720, Hidden: hidden})
		win.Page().LoadURL("gfsync://localhost/ui/")
		mygo.App.OnSecondInstance(func([]string, string) {
			win.Restore()
			win.Show() // also focuses
		})
		if !separate {
			if err := migrateLogin(); err != nil {
				mygo.Dialog.Error("Check start at sign-in", err.Error())
			}
		}
		startTray(win)
		startBackgroundSync()
		if !separate && stableTag.MatchString(version) {
			go checkUpdate(context.Background(), false)
		}
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}

// failStart shows why the app cannot start and exits: started from an icon, nobody sees the log.
// A dialog works only after App.Run.
func failStart(dir string, err error) {
	text := fmt.Sprintf("%s\n\n%v", filepath.Join(dir, "settings.db"), err)
	log.Print("cannot read settings: ", text)
	mygo.App.WhenReady(func() {
		mygo.Dialog.Error("KaliumDrive cannot read its settings", text)
		mygo.App.Exit(1)
	})
	if err := mygo.App.Run(); err != nil {
		log.Print(err)
	}
	os.Exit(1)
}
