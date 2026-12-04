package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

var (
	serverVersion = "v1.2.0"
)

type AgentSession struct {
	ID        string          `json:"id"`
	Hostname  string          `json:"hostname"`
	OS        string          `json:"os"`
	Version   string          `json:"version"`
	Variant   string          `json:"variant"`
	Connected time.Time       `json:"connected"`
	Displays  []interface{}   `json:"displays"`
	Conn      *websocket.Conn `json:"-"`
	mu        sync.Mutex
}

var (
	agents   = make(map[string]*AgentSession)
	agentsMu sync.RWMutex

	activeBinDir = "./bin"
	buildMu      sync.Mutex

	upgrader = websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return true // Accepter toutes les origines pour le dashboard
		},
	}
)

func findAgentSrc(specifiedDir string) string {
	return findSourceDir(specifiedDir, "agent")
}

func findCleanAgentSrc(specifiedDir string) string {
	return findSourceDir(specifiedDir, "agent-clean")
}

func findSourceDir(specifiedDir, subdir string) string {
	candidates := []string{
		specifiedDir,
		"./" + subdir,
		"../" + subdir,
	}
	if execPath, err := os.Executable(); err == nil {
		execDir := filepath.Dir(execPath)
		candidates = append(candidates,
			filepath.Join(execDir, subdir),
			filepath.Join(execDir, "..", subdir),
			filepath.Join(execDir, "..", "..", subdir),
		)
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if fi, err := os.Stat(filepath.Join(c, "main.go")); err == nil && !fi.IsDir() {
			if abs, err := filepath.Abs(c); err == nil {
				return abs
			}
			return c
		}
	}
	return ""
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func detectRequestProto(r *http.Request, host string) string {
	cleanHost := strings.Split(host, ":")[0]
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" || strings.Contains(r.Header.Get("CF-Visitor"), "https") {
		return "https"
	}
	if strings.Contains(cleanHost, ".") &&
		!strings.HasPrefix(cleanHost, "127.") &&
		!strings.HasPrefix(cleanHost, "192.168.") &&
		!strings.HasPrefix(cleanHost, "10.") &&
		!strings.HasPrefix(cleanHost, "172.") &&
		cleanHost != "localhost" {
		return "https"
	}
	return "http"
}

func getCompilerInfo() (bool, string) {
	goPath, err := exec.LookPath("go")
	if err != nil {
		return false, "Compilateur Go ('go') introuvable dans PATH"
	}
	out, err := exec.Command(goPath, "version").CombinedOutput()
	if err != nil {
		return true, "Go présent"
	}
	return true, strings.TrimSpace(string(out))
}

type GitHubAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type GitHubRelease struct {
	TagName     string        `json:"tag_name"`
	Name        string        `json:"name"`
	Body        string        `json:"body"`
	PublishedAt string        `json:"published_at"`
	HtmlURL     string        `json:"html_url"`
	Assets      []GitHubAsset `json:"assets"`
}

func fetchLatestRelease(repo string) (*GitHubRelease, error) {
	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repo)
	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "ak-ses-server")
	req.Header.Set("Accept", "application/vnd.github.v3+json")

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API a repondu avec statut %d", resp.StatusCode)
	}

	var rel GitHubRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, err
	}
	return &rel, nil
}

func downloadAsset(assetURL, destPath string) error {
	client := &http.Client{Timeout: 120 * time.Second}
	req, err := http.NewRequest(http.MethodGet, assetURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "ak-ses-server")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("statut HTTP %d lors du telechargement", resp.StatusCode)
	}

	tmpFile := destPath + fmt.Sprintf(".tmp_%d", time.Now().UnixNano())
	out, err := os.OpenFile(tmpFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}

	written, err := io.Copy(out, resp.Body)
	out.Close()
	if err != nil {
		_ = os.Remove(tmpFile)
		return err
	}

	if written < 100000 {
		_ = os.Remove(tmpFile)
		return fmt.Errorf("fichier telecharge incomplet (%d octets)", written)
	}

	_ = os.Remove(destPath)
	if err := os.Rename(tmpFile, destPath); err != nil {
		_ = os.Remove(tmpFile)
		return err
	}

	return nil
}

func extractAndApplyServerTarGz(tarGzPath, targetDir string) error {
	f, err := os.Open(tarGzPath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		cleanName := filepath.Clean(hdr.Name)
		if strings.HasPrefix(cleanName, "..") || cleanName == "." {
			continue
		}

		destPath := filepath.Join(targetDir, cleanName)
		if hdr.Typeflag == tar.TypeDir {
			_ = os.MkdirAll(destPath, 0755)
			continue
		}

		if hdr.Typeflag == tar.TypeReg {
			_ = os.MkdirAll(filepath.Dir(destPath), 0755)
			tmpDest := destPath + fmt.Sprintf(".tmp_%d", time.Now().UnixNano())
			out, err := os.OpenFile(tmpDest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode))
			if err != nil {
				continue
			}
			_, _ = io.Copy(out, tr)
			out.Close()
			_ = os.Chmod(tmpDest, os.FileMode(hdr.Mode))
			_ = os.Remove(destPath)
			if err := os.Rename(tmpDest, destPath); err != nil {
				data, rErr := os.ReadFile(tmpDest)
				if rErr == nil {
					_ = os.WriteFile(destPath, data, os.FileMode(hdr.Mode))
				}
				_ = os.Remove(tmpDest)
			}
		}
	}
	return nil
}

func autoUpdateRoutine(repo, binDir string) {
	// Attendre 15s au demarrage pour laisser le serveur initialiser son ecoute
	time.Sleep(15 * time.Second)

	check := func() {
		rel, err := fetchLatestRelease(repo)
		if err != nil {
			return
		}

		var agentAsset, cleanAgentAsset, serverLinuxAsset string
		for _, a := range rel.Assets {
			nameLower := strings.ToLower(a.Name)
			if nameLower == "ak-ses-agent.exe" || (strings.Contains(nameLower, "clean") && strings.HasSuffix(nameLower, ".exe")) {
				cleanAgentAsset = a.BrowserDownloadURL
			} else if strings.Contains(nameLower, "agent") && strings.HasSuffix(nameLower, ".exe") {
				agentAsset = a.BrowserDownloadURL
			}
			if strings.Contains(nameLower, "server-linux") && strings.HasSuffix(nameLower, ".tar.gz") {
				serverLinuxAsset = a.BrowserDownloadURL
			}
		}

		agentPath := filepath.Join(binDir, "agent.exe")
		agentExists := false
		if _, err := os.Stat(agentPath); err == nil {
			agentExists = true
		}

		// 1. Auto-update du binaire agent si nouvelle release OU si agent.exe absent
		if (rel.TagName != serverVersion || !agentExists) && agentAsset != "" {
			log.Printf("[*] Auto-update agent: telechargement %s depuis release %s...", agentAsset, rel.TagName)
			if err := downloadAsset(agentAsset, agentPath); err == nil {
				log.Printf("[+] Binaire agent.exe mis a jour vers %s", rel.TagName)
				sendUpdateToAgents(binDir, "", rel.TagName, "/dl/agent.exe")
			} else {
				log.Printf("[-] Echec auto-update agent.exe: %v", err)
			}
		}

		// 1.bis Auto-update du binaire agent-clean si present dans la release
		cleanPath := filepath.Join(binDir, "ak-ses-agent.exe")
		cleanExists := false
		if _, err := os.Stat(cleanPath); err == nil {
			cleanExists = true
		}
		if (rel.TagName != serverVersion || !cleanExists) && cleanAgentAsset != "" {
			log.Printf("[*] Auto-update agent-clean: telechargement %s depuis release %s...", cleanAgentAsset, rel.TagName)
			if err := downloadAsset(cleanAgentAsset, cleanPath); err == nil {
				log.Printf("[+] Binaire ak-ses-agent.exe mis a jour vers %s", rel.TagName)
				sendUpdateToAgents(binDir, "", rel.TagName, "/dl/ak-ses-agent.exe")
			} else {
				log.Printf("[-] Echec auto-update ak-ses-agent.exe: %v", err)
			}
		}

		// 2. Auto-update du serveur lui-meme si nouvelle release et execution sur Linux
		if rel.TagName != serverVersion && runtime.GOOS == "linux" && serverLinuxAsset != "" {
			log.Printf("[*] Auto-update serveur: nouvelle version %s detectee (actuelle: %s)", rel.TagName, serverVersion)
			execDir := "."
			if p, err := os.Executable(); err == nil {
				execDir = filepath.Dir(p)
			}
			tmpTarGz := filepath.Join(binDir, fmt.Sprintf("server_update_%s.tar.gz", rel.TagName))
			if err := downloadAsset(serverLinuxAsset, tmpTarGz); err == nil {
				log.Printf("[+] Archive release serveur telechargee. Application des fichiers dans %s...", execDir)
				if err := extractAndApplyServerTarGz(tmpTarGz, execDir); err == nil {
					_ = os.Remove(tmpTarGz)
					log.Printf("[+] Serveur mis a jour vers %s avec succes ! Redemarrage automatique du service...", rel.TagName)
					time.Sleep(1 * time.Second)
					os.Exit(0) // Systemd (Restart=always) redemarre le serveur sous 3s
				} else {
					log.Printf("[-] Echec extraction mise a jour serveur: %v", err)
				}
				_ = os.Remove(tmpTarGz)
			} else {
				log.Printf("[-] Echec telechargement release serveur: %v", err)
			}
		}
	}

	// Verification initiale au demarrage
	check()

	// Verification periodique toutes les 15 minutes
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		check()
	}
}

func sendUpdateToAgents(binDir, targetAgentID, version, downloadURL string) []string {
	agentsMu.RLock()
	defer agentsMu.RUnlock()

	nowTs := time.Now().Unix()
	buildPayload := func(urlPath string) ([]byte, bool) {
		var binFile string
		if strings.HasSuffix(strings.ToLower(urlPath), "/ak-ses-agent.exe") {
			binFile = filepath.Join(binDir, "ak-ses-agent.exe")
		} else if strings.HasSuffix(strings.ToLower(urlPath), "/agent.exe") {
			binFile = filepath.Join(binDir, "agent.exe")
		}

		sha := ""
		if binFile != "" {
			h, err := fileSHA256(binFile)
			if err != nil {
				return nil, false
			}
			sha = h
		}

		sep := "?"
		if strings.Contains(urlPath, "?") {
			sep = "&"
		}
		cacheBustedURL := fmt.Sprintf("%s%st=%d", urlPath, sep, nowTs)

		payload := map[string]interface{}{
			"type":    "self_update",
			"version": version,
			"url":     cacheBustedURL,
		}
		if sha != "" {
			payload["sha256"] = sha
		}
		b, _ := json.Marshal(payload)
		return b, true
	}

	var updated []string
	for id, a := range agents {
		if targetAgentID != "" && id != targetAgentID {
			continue
		}
		if a.Conn == nil {
			continue
		}

		effectiveURL := downloadURL
		if a.Variant == "clean" {
			// Ne jamais pousser l'ancien agent.exe vers un agent-clean
			if strings.HasSuffix(strings.ToLower(effectiveURL), "/agent.exe") {
				effectiveURL = "/dl/ak-ses-agent.exe"
			}
		} else if strings.HasSuffix(strings.ToLower(effectiveURL), "/ak-ses-agent.exe") && targetAgentID == "" {
			// Ne pas pousser ak-ses-agent.exe aux anciens agents lors d'un broadcast clean
			continue
		}

		msg, ok := buildPayload(effectiveURL)
		if !ok {
			continue
		}

		a.mu.Lock()
		err := a.Conn.WriteMessage(websocket.TextMessage, msg)
		a.mu.Unlock()
		if err == nil {
			updated = append(updated, id)
			log.Printf("[+] Ordre de mise a jour envoye a l'agent: %s (%s -> %s)", id, a.Variant, version)
		} else {
			log.Printf("[-] Echec envoi mise a jour a l'agent %s: %v", id, err)
		}
	}
	return updated
}

func main() {
	port := flag.Int("port", 8080, "Port d'écoute du serveur")
	binDir := flag.String("bin-dir", "./bin", "Dossier contenant l'agent compilé")
	agentSrc := flag.String("agent-src", "./agent", "Dossier contenant les sources Go de l'agent")
	cleanAgentSrc := flag.String("clean-agent-src", "./agent-clean", "Dossier contenant les sources Go de l'agent propre (per-user + tray)")
	gitRepo := flag.String("repo", "p7p55b/ak-ses", "Repository GitHub pour les mises a jour (owner/repo)")
	autoUpdate := flag.Bool("auto-update", true, "Verification et application automatique des mises a jour GitHub")
	flag.Parse()

	activeBinDir = *binDir
	_ = os.MkdirAll(*binDir, 0755)

	if *autoUpdate {
		go autoUpdateRoutine(*gitRepo, *binDir)
	}

	// 1. Route pour télécharger l'agent via cmd / powershell / curl / certutil
	http.HandleFunc("/dl/agent.exe", func(w http.ResponseWriter, r *http.Request) {
		agentPath := filepath.Join(*binDir, "agent.exe")
		if _, err := os.Stat(agentPath); os.IsNotExist(err) {
			http.Error(w, "Agent non encore compilé sur le serveur (agent.exe introuvable)", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Disposition", "attachment; filename=agent.exe")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		http.ServeFile(w, r, agentPath)
	})

	// 1.bis Script PowerShell one-liner à télécharger ou exécuter
	http.HandleFunc("/dl/run.ps1", func(w http.ResponseWriter, r *http.Request) {
		host := r.URL.Query().Get("server")
		if host == "" {
			host = r.Host
		}
		proto := "http"
		cleanHost := strings.Split(host, ":")[0]
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" || strings.Contains(r.Header.Get("CF-Visitor"), "https") {
			proto = "https"
		} else if strings.Contains(cleanHost, ".") &&
			!strings.HasPrefix(cleanHost, "127.") &&
			!strings.HasPrefix(cleanHost, "192.168.") &&
			!strings.HasPrefix(cleanHost, "10.") &&
			!strings.HasPrefix(cleanHost, "172.") &&
			cleanHost != "localhost" {
			proto = "https"
		}
		script := fmt.Sprintf(`[System.Net.ServicePointManager]::SecurityProtocol = [System.Net.SecurityProtocolType]::Tls12 -bor 3072
Stop-Process -Name "agent" -Force -ErrorAction SilentlyContinue
Start-Sleep -Milliseconds 600
$url = "%s://%s/dl/agent.exe?t=%d"
$out = "$env:TEMP\agent.exe"
(New-Object System.Net.WebClient).DownloadFile($url, $out)
Unblock-File $out -ErrorAction SilentlyContinue
Start-Process -FilePath $out -ArgumentList "-server %s" -WindowStyle Hidden
`, proto, host, time.Now().Unix(), host)
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate, max-age=0")
		w.Write([]byte(script))
	})

	// 1.ter Route pour télécharger l'agent propre (per-user + System Tray + registre natif)
	http.HandleFunc("/dl/ak-ses-agent.exe", func(w http.ResponseWriter, r *http.Request) {
		agentPath := filepath.Join(*binDir, "ak-ses-agent.exe")
		if _, err := os.Stat(agentPath); os.IsNotExist(err) {
			http.Error(w, "Agent propre non encore compilé sur le serveur (ak-ses-agent.exe introuvable)", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Disposition", "attachment; filename=ak-ses-agent.exe")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate, max-age=0")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		http.ServeFile(w, r, agentPath)
	})

	// 1.ter-bis Empreinte SHA-256 de l'agent propre (verification d'integrite pour scripts et auto-update)
	http.HandleFunc("/dl/ak-ses-agent.exe.sha256", func(w http.ResponseWriter, r *http.Request) {
		agentPath := filepath.Join(*binDir, "ak-ses-agent.exe")
		sum, err := fileSHA256(agentPath)
		if err != nil {
			http.Error(w, "Agent propre introuvable sur le serveur", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate, max-age=0")
		_, _ = fmt.Fprintf(w, "%s  ak-ses-agent.exe\n", sum)
	})

	// 1.quater Script d'installation CMD propre (curl.exe natif, sans %TEMP%, sans taskkill, sans admin)
	http.HandleFunc("/dl/install.cmd", func(w http.ResponseWriter, r *http.Request) {
		host := r.URL.Query().Get("server")
		if host == "" {
			host = r.Host
		}
		proto := detectRequestProto(r, host)
		script := fmt.Sprintf("@echo off\r\n"+
			"setlocal\r\n"+
			"set \"INSTALL_DIR=%%LOCALAPPDATA%%\\Programs\\ak-ses\"\r\n"+
			"set \"EXE_PATH=%%INSTALL_DIR%%\\ak-ses-agent.exe\"\r\n"+
			"if not exist \"%%INSTALL_DIR%%\" mkdir \"%%INSTALL_DIR%%\"\r\n"+
			"if exist \"%%EXE_PATH%%\" \"%%EXE_PATH%%\" -stop >nul 2>&1\r\n"+
			"echo Telechargement de AK-SES Remote Support...\r\n"+
			"curl.exe -fSL \"%s://%s/dl/ak-ses-agent.exe?t=%d\" -o \"%%EXE_PATH%%\" || exit /b 1\r\n"+
			"echo Installation utilisateur et configuration du demarrage automatique...\r\n"+
			"\"%%EXE_PATH%%\" -install -server \"%s\" || exit /b 1\r\n"+
			"echo Demarrage de AK-SES Remote Support...\r\n"+
			"start \"\" \"%%EXE_PATH%%\" -server \"%s\"\r\n"+
			"echo Termine. L'icone AK-SES est visible dans la zone de notification.\r\n",
			proto, host, time.Now().Unix(), host, host)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=install-akses.cmd")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate, max-age=0")
		_, _ = w.Write([]byte(script))
	})

	// 1.quinquies Script d'installation PowerShell propre (sans admin, verification SHA-256, sans iex/fenetre cachee)
	http.HandleFunc("/dl/install.ps1", func(w http.ResponseWriter, r *http.Request) {
		host := r.URL.Query().Get("server")
		if host == "" {
			host = r.Host
		}
		proto := detectRequestProto(r, host)
		script := fmt.Sprintf(`$ErrorActionPreference = "Stop"
$installDir = Join-Path $env:LOCALAPPDATA "Programs\ak-ses"
New-Item -ItemType Directory -Path $installDir -Force | Out-Null
$exePath = Join-Path $installDir "ak-ses-agent.exe"
$baseUrl = "%s://%s"
$url = "$baseUrl/dl/ak-ses-agent.exe?t=%d"
$shaUrl = "$baseUrl/dl/ak-ses-agent.exe.sha256"

if (Test-Path $exePath) {
    Write-Host "Arret propre de l'instance precedente..."
    & $exePath -stop | Out-Null
    Start-Sleep -Milliseconds 600
}

Write-Host "Telechargement de AK-SES Remote Support..."
Invoke-WebRequest -Uri $url -OutFile $exePath -UseBasicParsing

try {
    $expectedLine = (Invoke-WebRequest -Uri $shaUrl -UseBasicParsing).Content.Trim()
    $expectedHash = ($expectedLine -split '\s+')[0].ToLower()
    if ($expectedHash.Length -eq 64) {
        $actualHash = (Get-FileHash -Path $exePath -Algorithm SHA256).Hash.ToLower()
        if ($actualHash -ne $expectedHash) {
            Remove-Item -Path $exePath -Force -ErrorAction SilentlyContinue
            throw "Verification SHA-256 echouee (attendu: $expectedHash, recu: $actualHash)"
        }
        Write-Host "Integrite SHA-256 verifiee avec succes."
    }
} catch {
    Write-Warning "Verification SHA-256 ignoree : $($_.Exception.Message)"
}

Write-Host "Configuration du demarrage utilisateur (sans droits admin)..."
& $exePath -install -server "%s"

Write-Host "Demarrage de AK-SES Remote Support..."
Start-Process -FilePath $exePath -ArgumentList "-server", "%s"
Write-Host "Termine. L'icone AK-SES est visible dans la zone de notification."
`, proto, host, time.Now().Unix(), host, host)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=install-akses.ps1")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate, max-age=0")
		_, _ = w.Write([]byte(script))
	})

	// 2. API pour lister les agents connectés
	http.HandleFunc("/api/agents", func(w http.ResponseWriter, r *http.Request) {
		agentsMu.RLock()
		defer agentsMu.RUnlock()

		list := make([]*AgentSession, 0, len(agents))
		for _, a := range agents {
			list = append(list, a)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(list)
	})

	// 2.bis API d'information sur le compilateur et l'agent
	http.HandleFunc("/api/compiler-info", func(w http.ResponseWriter, r *http.Request) {
		goOk, goVer := getCompilerInfo()
		srcDir := findAgentSrc(*agentSrc)
		cleanSrcDir := findCleanAgentSrc(*cleanAgentSrc)
		agentPath := filepath.Join(*binDir, "agent.exe")
		fi, statErr := os.Stat(agentPath)
		cleanPath := filepath.Join(*binDir, "ak-ses-agent.exe")
		cleanFi, cleanStatErr := os.Stat(cleanPath)

		resp := map[string]interface{}{
			"go_installed":          goOk,
			"go_version":            goVer,
			"agent_src_found":       srcDir != "",
			"agent_src_dir":         srcDir,
			"agent_exists":          statErr == nil,
			"clean_agent_src_found": cleanSrcDir != "",
			"clean_agent_exists":    cleanStatErr == nil,
			"current_host":          r.Host,
		}
		if statErr == nil {
			resp["agent_size"] = fi.Size()
			resp["agent_modified"] = fi.ModTime().Format("2006-01-02 15:04:05")
		}
		if cleanStatErr == nil {
			resp["clean_agent_size"] = cleanFi.Size()
			resp["clean_agent_modified"] = cleanFi.ModTime().Format("2006-01-02 15:04:05")
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	})

	// 2.ter API pour compiler une version personnalisée de l'agent
	http.HandleFunc("/api/compile", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Méthode non autorisée (POST requis)", http.StatusMethodNotAllowed)
			return
		}

		type CompileReq struct {
			Server      string `json:"server"`
			HideConsole *bool  `json:"hide_console"`
			Arch        string `json:"arch"`
		}

		var req CompileReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			// Si le body n'est pas du JSON, tester si passé en query
			req.Server = r.URL.Query().Get("server")
		}

		serverHost := strings.TrimSpace(req.Server)
		if serverHost == "" {
			serverHost = r.Host
		}

		// Nettoyage de l'adresse saisie
		serverHost = strings.TrimPrefix(serverHost, "https://")
		serverHost = strings.TrimPrefix(serverHost, "http://")
		serverHost = strings.TrimRight(serverHost, "/")
		serverHost = strings.TrimSpace(serverHost)

		if serverHost == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Nom de domaine ou adresse du serveur invalide/vide.",
			})
			return
		}

		arch := req.Arch
		if arch == "" {
			arch = "amd64"
		}

		hideConsole := true
		if req.HideConsole != nil {
			hideConsole = *req.HideConsole
		}

		buildMu.Lock()
		defer buildMu.Unlock()

		goPath, err := exec.LookPath("go")
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Compilateur Go ('go') introuvable dans le PATH du serveur.",
			})
			return
		}

		realSrc := findAgentSrc(*agentSrc)
		if realSrc == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Dossier source de l'agent ('agent/main.go') introuvable sur le serveur.",
			})
			return
		}

		_ = os.MkdirAll(*binDir, 0755)
		tmpExe := filepath.Join(*binDir, fmt.Sprintf("agent_build_%d.exe", time.Now().UnixNano()))
		targetExe := filepath.Join(*binDir, "agent.exe")

		ldflags := fmt.Sprintf("-X 'main.defaultServer=%s' -X 'main.agentVersion=%s' -s -w", serverHost, serverVersion)
		if hideConsole {
			ldflags += " -H=windowsgui"
		}

		homeDir, _ := os.UserHomeDir()
		if homeDir == "" {
			homeDir = "/root"
		}

		buildCmd := exec.Command(goPath, "build", "-trimpath", "-ldflags", ldflags, "-o", tmpExe, ".")
		buildCmd.Dir = realSrc
		buildCmd.Env = append(os.Environ(),
			"CGO_ENABLED=0",
			"GOOS=windows",
			fmt.Sprintf("GOARCH=%s", arch),
			"HOME="+homeDir,
			"GOPATH="+filepath.Join(homeDir, "go"),
			"GOCACHE="+filepath.Join(homeDir, ".cache", "go-build"),
			"GOMODCACHE="+filepath.Join(homeDir, "go", "pkg", "mod"),
		)

		log.Printf("[*] Compilation agent en cours pour '%s' (arch: %s, gui: %v)...", serverHost, arch, hideConsole)
		start := time.Now()
		output, err := buildCmd.CombinedOutput()
		elapsed := time.Since(start)

		if err != nil {
			_ = os.Remove(tmpExe)
			log.Printf("[-] Échec compilation: %v\n%s", err, string(output))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Erreur compilation: %v", err),
				"output":  string(output),
			})
			return
		}

		// Signature si script sign_agent.ps1 disponible et sur Windows
		if runtime.GOOS == "windows" {
			signScript := "sign_agent.ps1"
			if _, statErr := os.Stat(signScript); statErr == nil {
				_ = exec.Command("powershell", "-ExecutionPolicy", "Bypass", "-File", signScript).Run()
			}
		}

		// Remplacement sécurisé du fichier agent.exe
		_ = os.Remove(targetExe)
		if err := os.Rename(tmpExe, targetExe); err != nil {
			// Repli sur copie binaire si rename entre volumes différents ou verrouillé
			input, rErr := os.ReadFile(tmpExe)
			if rErr == nil {
				_ = os.WriteFile(targetExe, input, 0755)
				_ = os.Remove(tmpExe)
			} else {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"error":   fmt.Sprintf("Erreur remplacement agent.exe: %v", rErr),
				})
				return
			}
		}

		fi, statErr := os.Stat(targetExe)
		var size int64 = 0
		if statErr == nil {
			size = fi.Size()
		}

		log.Printf("[+] Agent compilé avec succès en %v (%d octets) pour '%s'", elapsed.Round(time.Millisecond), size, serverHost)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":      true,
			"server":       serverHost,
			"size":         size,
			"duration_ms":  elapsed.Milliseconds(),
			"download_url": fmt.Sprintf("/dl/agent.exe?v=%d", time.Now().Unix()),
			"build_time":   time.Now().Format("2006-01-02 15:04:05"),
			"message":      fmt.Sprintf("Agent compilé avec succès pour '%s' (taille: %.2f MB)", serverHost, float64(size)/(1024*1024)),
		})
	})

	// 2.ter-bis API pour compiler la version propre de l'agent (per-user, tray, registre natif, symboles conserves)
	http.HandleFunc("/api/compile-clean", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Méthode non autorisée (POST requis)", http.StatusMethodNotAllowed)
			return
		}

		type CompileCleanReq struct {
			Server string `json:"server"`
			Arch   string `json:"arch"`
		}

		var req CompileCleanReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			req.Server = r.URL.Query().Get("server")
		}

		serverHost := strings.TrimSpace(req.Server)
		if serverHost == "" {
			serverHost = r.Host
		}
		serverHost = strings.TrimPrefix(serverHost, "https://")
		serverHost = strings.TrimPrefix(serverHost, "http://")
		serverHost = strings.TrimRight(serverHost, "/")
		serverHost = strings.TrimSpace(serverHost)

		if serverHost == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Nom de domaine ou adresse du serveur invalide/vide.",
			})
			return
		}

		arch := req.Arch
		if arch == "" {
			arch = "amd64"
		}

		buildMu.Lock()
		defer buildMu.Unlock()

		goPath, err := exec.LookPath("go")
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Compilateur Go ('go') introuvable dans le PATH du serveur.",
			})
			return
		}

		realSrc := findCleanAgentSrc(*cleanAgentSrc)
		if realSrc == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Dossier source de l'agent propre ('agent-clean/main.go') introuvable sur le serveur.",
			})
			return
		}

		_ = os.MkdirAll(*binDir, 0755)
		tmpExe := filepath.Join(*binDir, fmt.Sprintf("ak-ses-agent_build_%d.exe", time.Now().UnixNano()))
		targetExe := filepath.Join(*binDir, "ak-ses-agent.exe")

		// Generer les ressources Windows (.syso : versioninfo + manifest + icone) si goversioninfo est disponible
		if gviPath, gviErr := exec.LookPath("goversioninfo"); gviErr == nil {
			if _, statErr := os.Stat(filepath.Join(realSrc, "versioninfo.json")); statErr == nil {
				sysoArgs := []string{"-o", fmt.Sprintf("resource_windows_%s.syso", arch), "versioninfo.json"}
				if arch == "amd64" {
					sysoArgs = append([]string{"-64"}, sysoArgs...)
				}
				if _, icoErr := os.Stat(filepath.Join(realSrc, "icon.ico")); icoErr == nil {
					sysoArgs = append([]string{"-icon=icon.ico"}, sysoArgs...)
				}
				gviCmd := exec.Command(gviPath, sysoArgs...)
				gviCmd.Dir = realSrc
				_ = gviCmd.Run()
			}
		}

		// Pas de -s -w pour conserver les symboles Go (reduit les faux positifs AV)
		ldflags := fmt.Sprintf("-X 'main.defaultServer=%s' -X 'main.agentVersion=%s' -H=windowsgui", serverHost, serverVersion)

		homeDir, _ := os.UserHomeDir()
		if homeDir == "" {
			homeDir = "/root"
		}

		buildCmd := exec.Command(goPath, "build", "-ldflags", ldflags, "-o", tmpExe, ".")
		buildCmd.Dir = realSrc
		buildCmd.Env = append(os.Environ(),
			"CGO_ENABLED=0",
			"GOOS=windows",
			fmt.Sprintf("GOARCH=%s", arch),
			"HOME="+homeDir,
			"GOPATH="+filepath.Join(homeDir, "go"),
			"GOCACHE="+filepath.Join(homeDir, ".cache", "go-build"),
			"GOMODCACHE="+filepath.Join(homeDir, "go", "pkg", "mod"),
		)

		log.Printf("[*] Compilation agent propre en cours pour '%s' (arch: %s)...", serverHost, arch)
		start := time.Now()
		output, err := buildCmd.CombinedOutput()
		elapsed := time.Since(start)

		if err != nil {
			_ = os.Remove(tmpExe)
			log.Printf("[-] Échec compilation agent propre: %v\n%s", err, string(output))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Erreur compilation: %v", err),
				"output":  string(output),
			})
			return
		}

		_ = os.Remove(targetExe)
		if err := os.Rename(tmpExe, targetExe); err != nil {
			input, rErr := os.ReadFile(tmpExe)
			if rErr == nil {
				_ = os.WriteFile(targetExe, input, 0755)
				_ = os.Remove(tmpExe)
			} else {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"error":   fmt.Sprintf("Erreur remplacement ak-ses-agent.exe: %v", rErr),
				})
				return
			}
		}

		fi, statErr := os.Stat(targetExe)
		var size int64 = 0
		if statErr == nil {
			size = fi.Size()
		}

		log.Printf("[+] Agent propre compilé avec succès en %v (%d octets) pour '%s'", elapsed.Round(time.Millisecond), size, serverHost)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":      true,
			"server":       serverHost,
			"size":         size,
			"duration_ms":  elapsed.Milliseconds(),
			"download_url": fmt.Sprintf("/dl/ak-ses-agent.exe?v=%d", time.Now().Unix()),
			"build_time":   time.Now().Format("2006-01-02 15:04:05"),
			"message":      fmt.Sprintf("Agent propre compilé avec succès pour '%s' (taille: %.2f MB)", serverHost, float64(size)/(1024*1024)),
		})
	})

	// 2.quater API pour verifier les mises a jour GitHub
	http.HandleFunc("/api/updates/check", func(w http.ResponseWriter, r *http.Request) {
		rel, err := fetchLatestRelease(*gitRepo)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Erreur requete GitHub: %v", err),
			})
			return
		}

		var assetName, assetURL string
		var assetSize int64
		for _, a := range rel.Assets {
			if strings.Contains(strings.ToLower(a.Name), "agent") && strings.HasSuffix(strings.ToLower(a.Name), ".exe") {
				assetName = a.Name
				assetURL = a.BrowserDownloadURL
				assetSize = a.Size
				break
			}
		}

		agentsMu.RLock()
		totalAgents := len(agents)
		outdatedCount := 0
		for _, a := range agents {
			if a.Version != rel.TagName {
				outdatedCount++
			}
		}
		agentsMu.RUnlock()

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":                true,
			"repo":                   *gitRepo,
			"current_server_version": serverVersion,
			"latest_version":         rel.TagName,
			"release_name":           rel.Name,
			"release_notes":          rel.Body,
			"published_at":           rel.PublishedAt,
			"html_url":               rel.HtmlURL,
			"asset_name":             assetName,
			"asset_url":              assetURL,
			"asset_size":             assetSize,
			"update_available":       rel.TagName != serverVersion,
			"connected_agents_count": totalAgents,
			"outdated_agents_count":  outdatedCount,
		})
	})

	// 2.quinquies API pour appliquer la mise a jour GitHub (telechargement release + envoi ordre aux agents)
	http.HandleFunc("/api/updates/apply", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST requis", http.StatusMethodNotAllowed)
			return
		}

		type ApplyReq struct {
			AgentID         string `json:"agent_id"`
			DownloadRelease *bool  `json:"download_release"`
			Version         string `json:"version"`
			URL             string `json:"url"`
		}
		var req ApplyReq
		_ = json.NewDecoder(r.Body).Decode(&req)

		downloadRelease := true
		if req.DownloadRelease != nil {
			downloadRelease = *req.DownloadRelease
		}

		targetVersion := req.Version
		downloadURL := req.URL
		if downloadURL == "" {
			downloadURL = "/dl/agent.exe"
		}

		if downloadRelease {
			rel, err := fetchLatestRelease(*gitRepo)
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"error":   fmt.Sprintf("Erreur verification release GitHub: %v", err),
				})
				return
			}

			targetVersion = rel.TagName
			var assetURL string
			for _, a := range rel.Assets {
				if strings.Contains(strings.ToLower(a.Name), "agent") && strings.HasSuffix(strings.ToLower(a.Name), ".exe") {
					assetURL = a.BrowserDownloadURL
					break
				}
			}

			if assetURL == "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"error":   "Aucun asset agent .exe trouve dans la release GitHub.",
				})
				return
			}

			log.Printf("[*] Telechargement de la release GitHub: %s (%s)...", rel.TagName, assetURL)
			agentPath := filepath.Join(*binDir, "agent.exe")
			if err := downloadAsset(assetURL, agentPath); err != nil {
				log.Printf("[-] Echec telechargement release: %v", err)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"error":   fmt.Sprintf("Erreur telechargement du binaire release: %v", err),
				})
				return
			}
			log.Printf("[+] Binaire release %s installe dans %s", rel.TagName, agentPath)
		}

		if targetVersion == "" {
			targetVersion = "latest"
		}

		updated := sendUpdateToAgents(*binDir, req.AgentID, targetVersion, downloadURL)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":        true,
			"version":        targetVersion,
			"updated_agents": updated,
			"count":          len(updated),
			"message":        fmt.Sprintf("Ordre de mise a jour diffuse a %d agent(s)", len(updated)),
		})
	})

	// 2.sexies API pour diffuser le binaire agent localement compile (/dl/agent.exe)
	http.HandleFunc("/api/updates/push-local", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST requis", http.StatusMethodNotAllowed)
			return
		}
		type PushReq struct {
			AgentID string `json:"agent_id"`
		}
		var req PushReq
		_ = json.NewDecoder(r.Body).Decode(&req)

		agentPath := filepath.Join(*binDir, "agent.exe")
		cleanPath := filepath.Join(*binDir, "ak-ses-agent.exe")
		_, agentErr := os.Stat(agentPath)
		_, cleanErr := os.Stat(cleanPath)
		if os.IsNotExist(agentErr) && os.IsNotExist(cleanErr) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Aucun binaire agent compile sur le serveur (compilez agent ou clean d'abord)",
			})
			return
		}

		updated := sendUpdateToAgents(*binDir, req.AgentID, "local-build", "/dl/agent.exe")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":        true,
			"version":        "local-build",
			"updated_agents": updated,
			"count":          len(updated),
			"message":        fmt.Sprintf("Ordre de mise a jour diffuse a %d agent(s)", len(updated)),
		})
	})

	// 3. WebSocket pour l'Agent (flux vidéo + réception inputs)
	http.HandleFunc("/ws/agent", handleAgentWS)

	// 4. WebSocket pour le Dashboard Admin (réception flux vidéo + envoi inputs)
	http.HandleFunc("/ws/admin", handleAdminWS)

	// 5. Interface Web Dashboard
	http.Handle("/", http.FileServer(http.Dir("./web")))

	addr := fmt.Sprintf(":%d", *port)
	log.Printf("======================================================")
	log.Printf("  Serveur ak-ses en écoute sur http://0.0.0.0%s", addr)
	log.Printf("  Dashboard Admin : http://localhost:%d", *port)
	log.Printf("  Téléchargement Agent : http://localhost:%d/dl/agent.exe", *port)
	log.Printf("======================================================")

	if err := http.ListenAndServe(addr, nil); err != nil {
		log.Fatalf("[-] Erreur serveur: %v", err)
	}
}

// WebSocket Agent
func handleAgentWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[-] Upgrade error (agent): %v", err)
		return
	}
	defer conn.Close()

	agentID := r.URL.Query().Get("id")
	if agentID == "" {
		agentID = fmt.Sprintf("agent-%d", time.Now().Unix())
	}
	hostname := r.URL.Query().Get("hostname")
	osName := r.URL.Query().Get("os")
	agentVer := r.URL.Query().Get("version")
	if agentVer == "" {
		agentVer = "v1.0.0"
	}
	variant := r.URL.Query().Get("variant")
	if variant == "" {
		variant = "legacy"
	}

	session := &AgentSession{
		ID:        agentID,
		Hostname:  hostname,
		OS:        osName,
		Version:   agentVer,
		Variant:   variant,
		Connected: time.Now(),
		Conn:      conn,
	}

	agentsMu.Lock()
	agents[agentID] = session
	agentsMu.Unlock()

	log.Printf("[+] Machine connectée: %s (%s, %s, %s, variant=%s)", agentID, hostname, osName, agentVer, variant)

	// Si un admin regardait deja cette machine, lui demander d'activer le stream
	if countViewers(agentID) > 0 {
		notifyAgentStreamControl(agentID, true, 20)
	}

	// Si l'agent connecte est dans une version plus ancienne que le serveur, lancer la mise a jour automatique
	if agentVer != "" && agentVer != serverVersion {
		log.Printf("[*] Agent %s connecte avec version obsolete (%s vs serveur %s). Envoi auto-update...", agentID, agentVer, serverVersion)
		go func(id, v string) {
			time.Sleep(2 * time.Second)
			dlURL := "/dl/agent.exe"
			if v == "clean" {
				dlURL = "/dl/ak-ses-agent.exe"
			}
			sendUpdateToAgents(activeBinDir, id, serverVersion, dlURL)
		}(agentID, variant)
	}

	defer func() {
		agentsMu.Lock()
		delete(agents, agentID)
		agentsMu.Unlock()
		log.Printf("[-] Machine déconnectée: %s", agentID)
		notifyAgentDisconnect(agentID)
	}()

	// Heartbeat : attente de messages (frames binaires ou pings) sous 30s
	const readTimeout = 30 * time.Second
	conn.SetReadDeadline(time.Now().Add(readTimeout))
	conn.SetPingHandler(func(appData string) error {
		conn.SetReadDeadline(time.Now().Add(readTimeout))
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(3*time.Second))
	})
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(readTimeout))
		return nil
	})

	// L'agent envoie des frames binaires ou des messages texte (displays info)
	for {
		conn.SetReadDeadline(time.Now().Add(readTimeout))
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			break
		}

		if msgType == websocket.BinaryMessage {
			// Diffuser l'image aux admins qui contrôlent cette machine
			broadcastFrame(agentID, data)
		} else if msgType == websocket.TextMessage {
			// Traitement d'informations de l'agent (ex: liste d'écrans)
			var msg map[string]interface{}
			if err := json.Unmarshal(data, &msg); err == nil {
				if msg["type"] == "displays" {
					if disps, ok := msg["displays"].([]interface{}); ok {
						agentsMu.Lock()
						if a, exists := agents[agentID]; exists {
							a.Displays = disps
						}
						agentsMu.Unlock()
						broadcastMessage(agentID, data)
					}
				}
			}
		}
	}
}

// Gestion des sessions Admin
type AdminViewer struct {
	agentID string
	conn    *websocket.Conn
}

var (
	viewers   = make(map[*websocket.Conn]*AdminViewer)
	viewersMu sync.RWMutex
)

func broadcastFrame(agentID string, frame []byte) {
	viewersMu.RLock()
	defer viewersMu.RUnlock()

	for conn, viewer := range viewers {
		if viewer.agentID == agentID {
			conn.WriteMessage(websocket.BinaryMessage, frame)
		}
	}
}

func broadcastMessage(agentID string, msg []byte) {
	viewersMu.RLock()
	defer viewersMu.RUnlock()

	for conn, viewer := range viewers {
		if viewer.agentID == agentID {
			conn.WriteMessage(websocket.TextMessage, msg)
		}
	}
}

func notifyAgentDisconnect(agentID string) {
	viewersMu.Lock()
	defer viewersMu.Unlock()

	msg, _ := json.Marshal(map[string]interface{}{
		"type":     "target_disconnected",
		"agent_id": agentID,
	})

	for conn, viewer := range viewers {
		if viewer.agentID == agentID {
			_ = conn.WriteMessage(websocket.TextMessage, msg)
			_ = conn.Close()
			delete(viewers, conn)
		}
	}
}

func countViewers(agentID string) int {
	viewersMu.RLock()
	defer viewersMu.RUnlock()
	c := 0
	for _, v := range viewers {
		if v.agentID == agentID {
			c++
		}
	}
	return c
}

func notifyAgentStreamControl(agentID string, start bool, fps int) {
	agentsMu.RLock()
	agent, exists := agents[agentID]
	agentsMu.RUnlock()
	if !exists || agent.Conn == nil {
		return
	}
	msgType := "stream_stop"
	if start {
		msgType = "stream_start"
	}
	msg, _ := json.Marshal(map[string]interface{}{
		"type": msgType,
		"fps":  fps,
	})
	agent.mu.Lock()
	_ = agent.Conn.WriteMessage(websocket.TextMessage, msg)
	agent.mu.Unlock()
	log.Printf("[*] Stream control vers %s: %s (viewers actifs: %d)", agentID, msgType, countViewers(agentID))
}

func handleAdminWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[-] Upgrade error (admin): %v", err)
		return
	}
	defer conn.Close()

	agentID := r.URL.Query().Get("id")
	viewer := &AdminViewer{
		agentID: agentID,
		conn:    conn,
	}

	viewersMu.Lock()
	previousCount := 0
	for _, v := range viewers {
		if v.agentID == agentID {
			previousCount++
		}
	}
	viewers[conn] = viewer
	viewersMu.Unlock()

	log.Printf("[+] Admin a ouvert le contrôle de l'agent: %s (viewers: %d)", agentID, previousCount+1)

	// Demarrer le flux video a la demande si premier viewer
	if previousCount == 0 {
		notifyAgentStreamControl(agentID, true, 20)
	}

	defer func() {
		viewersMu.Lock()
		delete(viewers, conn)
		remainingCount := 0
		for _, v := range viewers {
			if v.agentID == agentID {
				remainingCount++
			}
		}
		viewersMu.Unlock()
		log.Printf("[-] Admin a fermé le contrôle de l'agent: %s (viewers restants: %d)", agentID, remainingCount)

		// Mettre en veille complete le flux video si plus aucun admin ne regarde
		if remainingCount == 0 {
			notifyAgentStreamControl(agentID, false, 0)
		}
	}()

	// L'admin envoie des commandes (clavier/souris)
	for {
		msgType, message, err := conn.ReadMessage()
		if err != nil {
			break
		}

		if msgType == websocket.TextMessage {
			agentsMu.RLock()
			agent, exists := agents[agentID]
			agentsMu.RUnlock()

			if exists && agent.Conn != nil {
				agent.mu.Lock()
				agent.Conn.WriteMessage(websocket.TextMessage, message)
				agent.mu.Unlock()
			}
		}
	}
}
