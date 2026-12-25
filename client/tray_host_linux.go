package client

import (
	"os"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// trayHostAvailable says whether a panel shows tray icons now. mygo.NewTray succeeds without one (GNOME without
// the AppIndicator extension), so ask the session bus who owns the watcher name that icons register with.
var trayHostAvailable = func() bool { return sessionNameHasOwner("org.kde.StatusNotifierWatcher") }

// sessionBusNameHasOwner is nil without GIO or a session bus. MyGo does not expose its connection, but
// g_bus_get_sync hands out the same shared one; GIO is what MyGo itself loads.
var sessionBusNameHasOwner = sync.OnceValue(func() func(string) bool {
	gio, err := purego.Dlopen("libgio-2.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil
	}
	var (
		busGet     func(busType int32, cancellable, err uintptr) uintptr
		call       func(conn uintptr, name, path, iface, method string, params, replyType uintptr, flags, timeout int32, cancellable, err uintptr) uintptr
		newString  func(s string) uintptr
		newTuple   func(children unsafe.Pointer, n uintptr) uintptr
		child      func(v, i uintptr) uintptr
		getBoolean func(v uintptr) bool
		unref      func(v uintptr)
	)
	purego.RegisterLibFunc(&busGet, gio, "g_bus_get_sync")
	purego.RegisterLibFunc(&call, gio, "g_dbus_connection_call_sync")
	purego.RegisterLibFunc(&newString, gio, "g_variant_new_string")
	purego.RegisterLibFunc(&newTuple, gio, "g_variant_new_tuple")
	purego.RegisterLibFunc(&child, gio, "g_variant_get_child_value")
	purego.RegisterLibFunc(&getBoolean, gio, "g_variant_get_boolean")
	purego.RegisterLibFunc(&unref, gio, "g_variant_unref")
	conn := busGet(2, 0, 0) // G_BUS_TYPE_SESSION
	if conn == 0 {
		return nil
	}
	return func(name string) bool {
		args := [1]uintptr{newString(name)}
		// A nil GError only drops the message; the call still returns 0 on failure.
		reply := call(conn, "org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus", "NameHasOwner",
			newTuple(unsafe.Pointer(&args[0]), 1), 0, 0, 1000, 0, 0)
		if reply == 0 {
			return false
		}
		defer unref(reply)
		owned := child(reply, 0)
		defer unref(owned)
		return getBoolean(owned)
	}
})

func sessionNameHasOwner(name string) bool {
	// Without an address GIO may launch a bus of its own, which has no panel.
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" && os.Getenv("XDG_RUNTIME_DIR") == "" {
		return false
	}
	has := sessionBusNameHasOwner()
	return has != nil && has(name)
}
