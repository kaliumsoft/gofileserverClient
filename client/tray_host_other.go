//go:build !linux

package client

// trayHostAvailable is always true here: the Windows notification area and the macOS menu bar are part of the
// system, so an icon that mygo.NewTray created is shown.
var trayHostAvailable = func() bool { return true }
