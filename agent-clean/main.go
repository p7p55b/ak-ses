package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"image/jpeg"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/kbinani/screenshot"
)

type InputMessage struct {
	Type    string  `json:"type"`
	Display int     `json:"display"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	Button  string  `json:"button"`
	DeltaY  int     `json:"deltaY"`
	Code    int     `json:"code"`
	Text    string  `json:"text"`
	URL     string  `json:"url"`
	Version string  `json:"version"`
	SHA256  string  `json:"sha256"`
	FPS     int     `json:"fps"`
}

type DisplayInfo struct {
	Index  int `json:"index"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

var (
	currentDisplayIndex = 0

	streamMu   sync.Mutex
	streaming  = false
	streamCond = sync.NewCond(&streamMu)
	activeFPS  = 20

	// defaultServer peut etre surcharge via config.json, -server ou -ldflags.
	defaultServer = "ak-ses-remote-agent.karpeekrn-uwu.site"

	// agentVersion doit rester aligne avec serverVersion pour la compatibilite ascendante.
	agentVersion = "v1.2.0"

	isConnected     atomic.Bool
	isSessionActive atomic.Bool
	userPaused      atomic.Bool
	consentPending  atomic.Bool

	requireConsent    = false
	autoUpdateEnabled = true

	quitCh   = make(chan struct{})
	quitOnce sync.Once
)

func requestQuit() {
	quitOnce.Do(func() {
		close(quitCh)
		streamMu.Lock()
		streamCond.Broadcast()
		streamMu.Unlock()
	})
}

func setStreamingState(enabled bool, fps int) {
	streamMu.Lock()
	streaming = enabled
	if fps > 0 {
		activeFPS = fps
	}
	if streaming {
		streamCond.Broadcast()
	}
	streamMu.Unlock()
}

func fastSampleHash(pix []byte) uint64 {
	var h uint64 = 14695981039346656037
	step := len(pix) / 8192
	if step < 4 {
		step = 4
	}
	for i := 0; i < len(pix); i += step {
		h ^= uint64(pix[i])
		h *= 1099511628211
	}
	return h
}

func main() {
	if currentExe, err := os.Executable(); err == nil {
		_ = os.Remove(currentExe + ".old")
	}

	fileCfg := loadAgentConfig()

	serverAddr := flag.String("server", defaultServer, "Adresse du serveur relais (ex: support.example.com)")
	targetID := flag.String("id", "", "Identifiant personnalise de la machine (defaut: hostname)")
	fps := flag.Int("fps", 20, "FPS cible pour le streaming (15-30)")
	quality := flag.Int("quality", 50, "Qualite JPEG (1-100)")
	installFlag := flag.Bool("install", false, "Installer l'agent pour l'utilisateur courant (%LOCALAPPDATA%\\Programs\\ak-ses) et activer le demarrage automatique")
	uninstallFlag := flag.Bool("uninstall", false, "Desinstaller l'agent utilisateur et retirer le demarrage automatique")
	stopFlag := flag.Bool("stop", false, "Arreter proprement une instance AK-SES en cours d'execution")
	consentFlag := flag.Bool("consent", false, "Demander une confirmation visuelle avant d'autoriser une session d'assistance")
	noAutoUpdate := flag.Bool("no-auto-update", false, "Desactiver les mises a jour automatiques a distance")
	noTray := flag.Bool("no-tray", false, "Desactiver l'icone dans la zone de notification")
	debug := flag.Bool("debug", false, "Activer les logs de debug")
	flag.Parse()

	explicitFlags := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) {
		explicitFlags[f.Name] = true
	})

	if !*debug {
		log.SetOutput(io.Discard)
	}

	if *stopFlag {
		if stopRunningAgent() {
			fmt.Println("Signal d'arret envoye a AK-SES Remote Support.")
		}
		return
	}

	if *uninstallFlag {
		if err := uninstallPerUser(); err != nil {
			fmt.Fprintf(os.Stderr, "Erreur desinstallation: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("ak-ses-agent desinstalle avec succes.")
		return
	}

	// Fusionner config.json et flags CLI (les flags explicites sont prioritaires)
	effectiveServer := *serverAddr
	if !explicitFlags["server"] && strings.TrimSpace(fileCfg.Server) != "" {
		effectiveServer = fileCfg.Server
	}

	effectiveID := *targetID
	if !explicitFlags["id"] && strings.TrimSpace(fileCfg.ID) != "" {
		effectiveID = fileCfg.ID
	}

	effectiveFPS := *fps
	if !explicitFlags["fps"] && fileCfg.FPS > 0 {
		effectiveFPS = fileCfg.FPS
	}

	effectiveQuality := *quality
	if !explicitFlags["quality"] && fileCfg.Quality > 0 {
		effectiveQuality = fileCfg.Quality
	}

	requireConsent = *consentFlag
	if !explicitFlags["consent"] && fileCfg.RequireConsent {
		requireConsent = true
	}

	autoUpdateEnabled = !*noAutoUpdate
	if !explicitFlags["no-auto-update"] && fileCfg.AutoUpdate != nil {
		autoUpdateEnabled = *fileCfg.AutoUpdate
	}

	rawAddr, scheme := parseServerAddr(effectiveServer)

	if *installFlag {
		au := autoUpdateEnabled
		cfgToSave := AgentConfig{
			Server:         rawAddr,
			ID:             effectiveID,
			FPS:            effectiveFPS,
			Quality:        effectiveQuality,
			RequireConsent: requireConsent,
			AutoUpdate:     &au,
		}
		destPath, err := installPerUser(cfgToSave)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Erreur installation: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("ak-ses-agent installe dans %s (demarrage automatique active).\n", destPath)
		return
	}

	hostname, _ := os.Hostname()
	if effectiveID == "" {
		effectiveID = fmt.Sprintf("%s-%s", hostname, runtime.GOARCH)
	}

	log.Printf("[+] Demarrage ak-ses-agent ID: %s (version: %s)", effectiveID, agentVersion)
	log.Printf("[+] Connexion vers %s://%s/ws/agent", scheme, rawAddr)

	// Le parametre variant=clean est ignore par les anciens serveurs (compatibilite totale)
	// et permet aux nouveaux serveurs de savoir qu'il s'agit de l'agent propre.
	u := url.URL{
		Scheme:   scheme,
		Host:     rawAddr,
		Path:     "/ws/agent",
		RawQuery: fmt.Sprintf("id=%s&hostname=%s&os=%s&version=%s&variant=clean", url.QueryEscape(effectiveID), url.QueryEscape(hostname), runtime.GOOS, url.QueryEscape(agentVersion)),
	}

	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	go func() {
		<-interrupt
		requestQuit()
	}()

	// Boucle reseau en arriere-plan pour laisser le thread principal au System Tray Windows
	go runAgentLoop(u, scheme, rawAddr, effectiveFPS, effectiveQuality)

	if runtime.GOOS == "windows" && !*noTray {
		runTray(rawAddr)
	} else {
		<-quitCh
	}
}

func parseServerAddr(addr string) (string, string) {
	rawAddr := strings.TrimRight(strings.TrimSpace(addr), "\x00 \t\r\n/")
	scheme := "ws"
	if strings.HasPrefix(rawAddr, "https://") {
		scheme = "wss"
		rawAddr = strings.TrimPrefix(rawAddr, "https://")
	} else if strings.HasPrefix(rawAddr, "http://") {
		scheme = "ws"
		rawAddr = strings.TrimPrefix(rawAddr, "http://")
	} else if strings.Contains(rawAddr, ".") &&
		!strings.HasPrefix(rawAddr, "127.") &&
		!strings.HasPrefix(rawAddr, "192.168.") &&
		!strings.HasPrefix(rawAddr, "10.") {
		scheme = "wss"
	}
	rawAddr = strings.TrimRight(rawAddr, "/")
	return rawAddr, scheme
}

func startSession(fps int, rawAddr string) {
	if userPaused.Load() {
		return
	}
	wasActive := isSessionActive.Swap(true)
	setStreamingState(true, fps)
	updateTrayTooltip(true, rawAddr)
	if !wasActive {
		showTrayNotification(
			"AK-SES - Session d'assistance active",
			"Un technicien est actuellement connecte a votre ecran. Clic droit sur l'icone AK-SES pour suspendre ou quitter.",
			niifInfo,
		)
	}
}

func stopSession(rawAddr string, notify bool) {
	wasActive := isSessionActive.Swap(false)
	setStreamingState(false, 0)
	updateTrayTooltip(isConnected.Load(), rawAddr)
	if wasActive && notify {
		showTrayNotification(
			"AK-SES Remote Support",
			"La session d'assistance a distance est terminee.",
			niifInfo,
		)
	}
}

func runAgentLoop(u url.URL, scheme, rawAddr string, defaultFPS, quality int) {
	for {
		select {
		case <-quitCh:
			return
		default:
		}

		conn, _, err := websocket.DefaultDialer.Dial(u.String(), nil)
		if err != nil {
			isConnected.Store(false)
			stopSession(rawAddr, false)
			updateTrayTooltip(false, rawAddr)
			log.Printf("[-] Echec connexion: %v. Nouvelle tentative dans 3s...", err)
			select {
			case <-quitCh:
				return
			case <-time.After(3 * time.Second):
				continue
			}
		}

		isConnected.Store(true)
		updateTrayTooltip(true, rawAddr)
		log.Println("[+] Connecte au serveur relais avec succes !")

		sendDisplays(conn)

		done := make(chan struct{})
		var writeMu sync.Mutex

		go func() {
			defer func() {
				close(done)
				streamMu.Lock()
				streamCond.Broadcast()
				streamMu.Unlock()
			}()

			for {
				_, message, err := conn.ReadMessage()
				if err != nil {
					log.Printf("[-] Connexion perdue (read): %v", err)
					return
				}

				var input InputMessage
				if err := json.Unmarshal(message, &input); err != nil {
					continue
				}

				switch input.Type {
				case "stream_start":
					if userPaused.Load() {
						continue
					}
					if requireConsent && !isSessionActive.Load() {
						if consentPending.CompareAndSwap(false, true) {
							reqFPS := input.FPS
							go func() {
								defer consentPending.Store(false)
								if askSessionConsent(rawAddr) && isConnected.Load() && !userPaused.Load() {
									startSession(reqFPS, rawAddr)
								}
							}()
						}
					} else {
						startSession(input.FPS, rawAddr)
					}
				case "stream_stop":
					stopSession(rawAddr, true)
				case "self_update":
					if autoUpdateEnabled {
						go performSelfUpdate(input.URL, input.SHA256, scheme, rawAddr)
					}
				case "select_display":
					num := screenshot.NumActiveDisplays()
					if input.Display >= 0 && input.Display < num {
						currentDisplayIndex = input.Display
					}
				default:
					handleInput(input)
				}
			}
		}()

		go func() {
			pingTicker := time.NewTicker(4 * time.Second)
			defer pingTicker.Stop()
			for {
				select {
				case <-done:
					return
				case <-quitCh:
					writeMu.Lock()
					_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
					writeMu.Unlock()
					_ = conn.Close()
					return
				case <-pingTicker.C:
					writeMu.Lock()
					_ = conn.WriteControl(websocket.PingMessage, []byte("hb"), time.Now().Add(3*time.Second))
					writeMu.Unlock()
				}
			}
		}()

		buf := new(bytes.Buffer)
		jpegOpts := &jpeg.Options{Quality: quality}
		var lastHash uint64
		var lastSent time.Time

		active := true
		for active {
			streamMu.Lock()
			for !streaming && active {
				select {
				case <-done:
					active = false
				case <-quitCh:
					active = false
				default:
				}
				if !active {
					break
				}
				streamCond.Wait()
			}
			currentFPS := activeFPS
			if currentFPS <= 0 {
				currentFPS = defaultFPS
			}
			streamMu.Unlock()

			if !active {
				break
			}

			select {
			case <-done:
				active = false
				continue
			case <-quitCh:
				active = false
				continue
			default:
			}

			if userPaused.Load() {
				time.Sleep(100 * time.Millisecond)
				continue
			}

			n := screenshot.NumActiveDisplays()
			if n == 0 {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			if currentDisplayIndex >= n {
				currentDisplayIndex = 0
			}

			bounds := screenshot.GetDisplayBounds(currentDisplayIndex)
			img, err := screenshot.CaptureRect(bounds)
			if err != nil {
				time.Sleep(50 * time.Millisecond)
				continue
			}

			h := fastSampleHash(img.Pix)
			now := time.Now()
			if h == lastHash && now.Sub(lastSent) < 1500*time.Millisecond {
				time.Sleep(time.Duration(1000/currentFPS) * time.Millisecond)
				continue
			}
			lastHash = h
			lastSent = now

			buf.Reset()
			if err := jpeg.Encode(buf, img, jpegOpts); err != nil {
				time.Sleep(50 * time.Millisecond)
				continue
			}

			writeMu.Lock()
			err = conn.WriteMessage(websocket.BinaryMessage, buf.Bytes())
			writeMu.Unlock()
			if err != nil {
				active = false
			}

			time.Sleep(time.Duration(1000/currentFPS) * time.Millisecond)
		}

		isConnected.Store(false)
		stopSession(rawAddr, true)
		updateTrayTooltip(false, rawAddr)
		_ = conn.Close()

		select {
		case <-quitCh:
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func sendDisplays(conn *websocket.Conn) {
	num := screenshot.NumActiveDisplays()
	displays := make([]DisplayInfo, num)
	for i := 0; i < num; i++ {
		b := screenshot.GetDisplayBounds(i)
		displays[i] = DisplayInfo{
			Index:  i,
			Width:  b.Dx(),
			Height: b.Dy(),
		}
	}
	payload, _ := json.Marshal(map[string]interface{}{
		"type":     "displays",
		"displays": displays,
	})
	_ = conn.WriteMessage(websocket.TextMessage, payload)
}

func handleInput(input InputMessage) {
	// Bloquer tout controle si l'utilisateur a suspendu l'acces ou si aucune session n'est active
	if userPaused.Load() || !isSessionActive.Load() {
		return
	}

	n := screenshot.NumActiveDisplays()
	if n == 0 {
		return
	}
	dispIdx := currentDisplayIndex
	if input.Display >= 0 && input.Display < n {
		dispIdx = input.Display
	}
	if dispIdx >= n {
		dispIdx = 0
	}

	bounds := screenshot.GetDisplayBounds(dispIdx)
	screenWidth := bounds.Dx()
	screenHeight := bounds.Dy()

	switch input.Type {
	case "mouse_move":
		absX := bounds.Min.X + int(input.X*float64(screenWidth))
		absY := bounds.Min.Y + int(input.Y*float64(screenHeight))
		MoveMouse(absX, absY)
	case "mouse_down":
		MouseButton(strings.ToLower(input.Button), true)
	case "mouse_up":
		MouseButton(strings.ToLower(input.Button), false)
	case "mouse_scroll":
		MouseScroll(input.DeltaY)
	case "key_down":
		if input.Code > 0 {
			KeyInput(uint16(input.Code), true)
		}
	case "key_up":
		if input.Code > 0 {
			KeyInput(uint16(input.Code), false)
		}
	case "key_text":
		for _, r := range input.Text {
			SendUnicodeChar(r)
		}
	}
}

func fetchExpectedSHA256(client *http.Client, binURL *url.URL) string {
	shaURL := *binURL
	shaURL.RawQuery = ""
	shaURL.Path = shaURL.Path + ".sha256"

	resp, err := client.Get(shaURL.String())
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(body))
	if len(fields) == 0 || len(fields[0]) != 64 {
		return ""
	}
	return strings.ToLower(fields[0])
}

func performSelfUpdate(targetURL, expectedSHA256, wsScheme, rawAddr string) {
	fullURL := strings.TrimSpace(targetURL)
	if fullURL == "" {
		return
	}
	if !strings.HasPrefix(fullURL, "http://") && !strings.HasPrefix(fullURL, "https://") {
		httpScheme := "http"
		if wsScheme == "wss" {
			httpScheme = "https"
		}
		if !strings.HasPrefix(fullURL, "/") {
			fullURL = "/" + fullURL
		}
		fullURL = fmt.Sprintf("%s://%s%s", httpScheme, rawAddr, fullURL)
	}

	parsed, err := url.Parse(fullURL)
	if err != nil {
		return
	}

	// 1. N'accepter que les mises a jour provenant exactement du serveur relais autorise
	if !strings.EqualFold(parsed.Host, rawAddr) {
		log.Printf("[-] Mise a jour refusee : hote non autorise (%s != %s)", parsed.Host, rawAddr)
		return
	}

	// 2. Ne jamais ecraser ak-ses-agent.exe par l'ancien binaire agent.exe
	// (protege notamment lors d'une connexion a un serveur non encore mis a jour)
	if !strings.HasSuffix(strings.ToLower(parsed.Path), "/ak-ses-agent.exe") {
		log.Printf("[-] Mise a jour ignoree : cible incompatible (%s)", parsed.Path)
		return
	}

	currentExe, err := os.Executable()
	if err != nil {
		return
	}
	if resolved, err := filepath.EvalSymlinks(currentExe); err == nil {
		currentExe = resolved
	}

	dir := filepath.Dir(currentExe)
	tmpExe := filepath.Join(dir, fmt.Sprintf("ak-ses-agent_upd_%d.tmp", time.Now().UnixNano()))
	oldExe := currentExe + ".old"

	client := &http.Client{Timeout: 90 * time.Second}

	expectedHash := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if expectedHash == "" {
		expectedHash = fetchExpectedSHA256(client, parsed)
	}

	resp, err := client.Get(fullURL)
	if err != nil {
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return
	}

	out, err := os.OpenFile(tmpExe, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return
	}

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(out, hasher), resp.Body)
	closeErr := out.Close()
	if err != nil || closeErr != nil || written < 100000 {
		_ = os.Remove(tmpExe)
		return
	}

	if expectedHash != "" {
		actualHash := hex.EncodeToString(hasher.Sum(nil))
		if actualHash != expectedHash {
			log.Printf("[-] Mise a jour rejetee : SHA-256 invalide (attendu %s, recu %s)", expectedHash, actualHash)
			_ = os.Remove(tmpExe)
			return
		}
	}

	_ = os.Remove(oldExe)
	if err := os.Rename(currentExe, oldExe); err != nil {
		_ = os.Remove(tmpExe)
		return
	}
	if err := os.Rename(tmpExe, currentExe); err != nil {
		_ = os.Rename(oldExe, currentExe)
		_ = os.Remove(tmpExe)
		return
	}

	showTrayNotification("AK-SES Remote Support", "Mise a jour appliquee. Redemarrage de l'agent...", niifInfo)

	args := os.Args[1:]
	cmd := exec.Command(currentExe, args...)
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		_ = os.Remove(currentExe)
		_ = os.Rename(oldExe, currentExe)
		return
	}

	os.Exit(0)
}
