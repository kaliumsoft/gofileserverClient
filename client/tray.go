package client

import (
	"context"
	_ "embed"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
)

// trayIcon is the middle of scripts/KyroDrive-multi.png, scaled down to 32x32.
//
//go:embed tray_icon.png
var trayIcon []byte

var openSettings = mygo.NewEvent[bool]("ui:open-settings")

// trayChanged wakes the tray refresh. One pending signal is enough, and the sender may hold desktop's lock.
var trayChanged = make(chan struct{}, 1)

func signalTray() {
	select {
	case trayChanged <- struct{}{}:
	default:
	}
}

// trayOps is what the tray menu needs from the sync folders; Service is the real one.
type trayOps interface {
	Mappings() ([]Mapping, error)
	SetPaused(mappingID string, paused bool) error
	Queue() QueueState
}

// The list of folders is read from the databases: after a state change, else only this often.
const trayReload = 10 * time.Second

type trayController struct {
	ops       trayOps
	setStatus func(string) // label of the first menu item
	setTip    func(string)

	quitting atomic.Bool
	busy     atomic.Bool // a bulk action runs
	bulkDone sync.WaitGroup
	mu       sync.Mutex
	note     string // the running bulk action, or what the last one could not do

	// Only refresh uses these.
	status, tip string
	folders     []Mapping
	loaded      time.Time
	rateAt      time.Time
	down, up    int64
	speed       AppStats
}

// hideToTray says whether closing or minimizing hides the window instead.
func hideToTray(prefOn, trayOK, hostOK, quitting bool) bool {
	return prefOn && trayOK && hostOK && !quitting
}

// TrayAvailable says whether a tray is there to hide the window in.
func (Service) TrayAvailable() bool { return trayHostAvailable() }

func (c *trayController) setNote(note string) {
	c.mu.Lock()
	c.note = note
	c.mu.Unlock()
	signalTray()
}

// setAll pauses all folders, or resumes the paused ones, in the background.
// It does nothing and reports false while another such action runs.
func (c *trayController) setAll(paused bool) bool {
	if !c.busy.CompareAndSwap(false, true) {
		return false
	}
	if paused {
		c.setNote("busy: pausing all")
	} else {
		c.setNote("busy: resuming all")
	}
	c.bulkDone.Add(1)
	go func() {
		defer c.bulkDone.Done()
		note := ""
		folders, err := c.ops.Mappings()
		if err != nil {
			log.Print("tray: ", err)
			note = "cannot read the sync folders"
		}
		failed := 0
		for _, m := range folders {
			if !paused && !m.Paused {
				continue
			}
			if err := c.ops.SetPaused(m.ID, paused); err != nil {
				failed++
				log.Printf("tray: %s: %v", m.Local, err)
			}
		}
		if failed > 0 {
			note = fmt.Sprintf("%d failed", failed)
		}
		c.setNote(note)
		c.busy.Store(false)
	}()
	return true
}

// show updates the texts that changed and reports whether the status label did.
func (c *trayController) show(status, tip string) bool {
	if tip != c.tip {
		c.tip = tip
		c.setTip(tip)
	}
	if status == c.status {
		return false
	}
	c.status = status
	c.setStatus(status)
	return true
}

func (c *trayController) refresh(reload bool) {
	if reload || time.Since(c.loaded) >= trayReload {
		folders, err := c.ops.Mappings()
		if err != nil {
			c.loaded = time.Time{}
			if c.show("Cannot read the sync folders", "GoFileServer Sync") {
				log.Print("tray: ", err)
			}
			return
		}
		c.folders, c.loaded = folders, time.Now()
	}
	// Service.Stats counts from its last call, which is the window's, so the tray counts its own rates.
	if sec := time.Since(c.rateAt).Seconds(); sec >= 0.9 {
		down, up := downBytes.Load(), upBytes.Load()
		c.speed = AppStats{DownKB: float64(down-c.down) / 1024 / sec, UpKB: float64(up-c.up) / 1024 / sec}
		c.rateAt, c.down, c.up = time.Now(), down, up
	}
	lines := trayStatusLines(c.ops.Queue(), c.folders, c.speed)
	c.mu.Lock()
	if c.note != "" {
		lines[0] += " · " + c.note
	}
	c.mu.Unlock()
	c.show(lines[0], "GoFileServer Sync\n"+strings.Join(lines, "\n"))
}

// run refreshes the texts every second, and at once after a state change.
func (c *trayController) run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	reload := true
	for {
		c.refresh(reload)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			reload = false
		case <-trayChanged:
			reload = true
		}
	}
}

// startTray adds the tray icon and lets closing and minimizing hide the window in it.
// Without an icon the window behaves as usual. Call it in App.WhenReady.
func startTray(win *mygo.Window) {
	c := &trayController{ops: Service{}}
	open := func() {
		win.Restore()
		win.Show() // also focuses
	}
	click := func(fn func()) func(*mygo.MenuItem, *mygo.Window) {
		return func(*mygo.MenuItem, *mygo.Window) { fn() }
	}
	status := &mygo.MenuItem{Label: "Starting…", Disabled: true}
	tray, err := mygo.NewTray(mygo.TrayOptions{ID: appConfigName, Icon: trayIcon, ToolTip: "GoFileServer Sync", Menu: mygo.NewMenu([]*mygo.MenuItem{
		status,
		mygo.Separator(),
		{Label: "Open", Click: click(open)},
		{Label: "Settings", Click: click(func() {
			open()
			if err := openSettings.Emit(win, true); err != nil {
				log.Print("tray: ", err)
			}
		})},
		mygo.Separator(),
		{Label: "Pause All", Click: click(func() { c.setAll(true) })},
		{Label: "Resume All", Click: click(func() { c.setAll(false) })},
		mygo.Separator(),
		{Label: "Exit", Click: click(func() {
			c.quitting.Store(true)
			mygo.App.Quit()
		})},
	})})
	if err != nil {
		log.Print("no tray icon: ", err)
		if !win.IsVisible() {
			win.Show() // started hidden: nothing else would open it
		}
		return
	}
	c.setStatus, c.setTip = status.SetLabel, tray.SetToolTip
	// MyGo reports no double click. Windows sends each of its two clicks, and the second one changes nothing.
	tray.OnClick(open)
	// Only reported here: each close or minimize asks again, as a panel can start or stop later.
	if !trayHostAvailable() {
		log.Print("no tray host: the window will not hide to the tray")
	}

	// Every quit starts here before the windows close: menu, signal, or the end of the OS session.
	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) { c.quitting.Store(true) })
	mygo.App.OnQuitCanceled(func() { c.quitting.Store(false) })
	hides := func() bool {
		on, err := Service{}.TrayHideEnabled()
		return hideToTray(on && err == nil, tray != nil, trayHostAvailable(), c.quitting.Load())
	}
	win.OnClose(func(e *mygo.CloseEvent) {
		if hides() {
			e.PreventDefault()
			win.Hide()
		}
	})
	// Minimizing cannot be canceled, so the minimized window is hidden.
	win.OnMinimize(func() {
		if hides() {
			win.Hide()
		}
	})
	// macOS: a click on the Dock icon brings a hidden window back.
	mygo.App.OnActivate(func(visible bool) {
		if !visible {
			open()
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	mygo.App.OnQuit(cancel)
	go c.run(ctx)
}
