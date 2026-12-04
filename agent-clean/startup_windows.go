//go:build windows

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows/registry"
)

const (
	runRegPath       = `Software\Microsoft\Windows\CurrentVersion\Run`
	runRegValue      = `AK-SES Remote Support`
	uninstallRegPath = `Software\Microsoft\Windows\CurrentVersion\Uninstall\AK-SES-Remote-Support`
	installedExe     = `ak-ses-agent.exe`
	appPublisher     = `Studio Foxxo`
	appDisplayName   = `AK-SES Remote Support`
)

func getPerUserInstallPath() (string, error) {
	localAppData := os.Getenv("LOCALAPPDATA")
	if localAppData == "" {
		return "", fmt.Errorf("variable LOCALAPPDATA introuvable")
	}
	return filepath.Join(localAppData, "Programs", "ak-ses", installedExe), nil
}

func isStartupEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runRegPath, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	val, _, err := k.GetStringValue(runRegValue)
	return err == nil && strings.TrimSpace(val) != ""
}

func setStartupEnabled(enable bool, exePath, serverHost string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runRegPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()

	if !enable {
		err := k.DeleteValue(runRegValue)
		if err == registry.ErrNotExist {
			return nil
		}
		return err
	}

	cmdVal := fmt.Sprintf(`"%s"`, exePath)
	if strings.TrimSpace(serverHost) != "" {
		cmdVal = fmt.Sprintf(`"%s" -server %s`, exePath, serverHost)
	}
	return k.SetStringValue(runRegValue, cmdVal)
}

func registerUninstallEntry(destPath string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, uninstallRegPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()

	displayVer := strings.TrimPrefix(agentVersion, "v")
	installDir := filepath.Dir(destPath)

	_ = k.SetStringValue("DisplayName", appDisplayName)
	_ = k.SetStringValue("DisplayVersion", displayVer)
	_ = k.SetStringValue("Publisher", appPublisher)
	_ = k.SetStringValue("InstallLocation", installDir)
	_ = k.SetStringValue("DisplayIcon", destPath+",0")
	_ = k.SetStringValue("UninstallString", fmt.Sprintf(`"%s" -uninstall`, destPath))
	_ = k.SetStringValue("QuietUninstallString", fmt.Sprintf(`"%s" -uninstall`, destPath))
	_ = k.SetDWordValue("NoModify", 1)
	_ = k.SetDWordValue("NoRepair", 1)

	if fi, err := os.Stat(destPath); err == nil {
		sizeKB := uint32(fi.Size() / 1024)
		if sizeKB == 0 {
			sizeKB = 1
		}
		_ = k.SetDWordValue("EstimatedSize", sizeKB)
	}
	return nil
}

func unregisterUninstallEntry() {
	_ = registry.DeleteKey(registry.CURRENT_USER, uninstallRegPath)
}

func installPerUser(cfg AgentConfig) (string, error) {
	srcPath, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(srcPath); err == nil {
		srcPath = resolved
	}

	destPath, err := getPerUserInstallPath()
	if err != nil {
		return "", err
	}

	installDir := filepath.Dir(destPath)
	if err := os.MkdirAll(installDir, 0755); err != nil {
		return "", err
	}

	// Arreter proprement une eventuelle instance deja lancee avant remplacement
	if stopRunningAgent() {
		time.Sleep(600 * time.Millisecond)
	}

	if !strings.EqualFold(srcPath, destPath) {
		in, err := os.Open(srcPath)
		if err != nil {
			return "", err
		}
		defer in.Close()

		out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
		if err != nil {
			return "", err
		}
		_, copyErr := io.Copy(out, in)
		closeErr := out.Close()
		if copyErr != nil {
			return "", copyErr
		}
		if closeErr != nil {
			return "", closeErr
		}
	}

	// Enregistrer la configuration externe (permet d'utiliser un binaire signe immuable)
	if err := saveAgentConfig(installDir, cfg); err != nil {
		return destPath, err
	}

	if err := setStartupEnabled(true, destPath, cfg.Server); err != nil {
		return destPath, err
	}

	// Enregistrer dans "Parametres -> Applications installees" (sans droits admin)
	_ = registerUninstallEntry(destPath)

	return destPath, nil
}

func uninstallPerUser() error {
	// Demander a une eventuelle instance active de se fermer proprement
	if stopRunningAgent() {
		time.Sleep(600 * time.Millisecond)
	}

	if err := setStartupEnabled(false, "", ""); err != nil {
		return err
	}
	unregisterUninstallEntry()

	destPath, err := getPerUserInstallPath()
	if err != nil {
		return err
	}
	installDir := filepath.Dir(destPath)
	_ = os.Remove(filepath.Join(installDir, configFileName))
	_ = os.Remove(destPath + ".old")
	_ = os.Remove(destPath)
	_ = os.Remove(installDir)
	return nil
}
