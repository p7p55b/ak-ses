//go:build !windows

package main

import "fmt"

func isStartupEnabled() bool {
	return false
}

func setStartupEnabled(enable bool, exePath, serverHost string) error {
	return fmt.Errorf("non supporte sur cet OS")
}

func installPerUser(serverHost string) (string, error) {
	return "", fmt.Errorf("installation per-user supportee uniquement sous Windows")
}

func uninstallPerUser() error {
	return fmt.Errorf("desinstallation per-user supportee uniquement sous Windows")
}

func runTray(serverHost string) {
	<-quitCh
}

func updateTrayTooltip(connected bool, serverHost string) {}

func MoveMouse(x, y int)                {}
func MouseButton(button string, d bool) {}
func MouseScroll(delta int)             {}
func KeyInput(vk uint16, down bool)     {}
func SendUnicodeChar(r rune)            {}
