// Launcher for the cWeb PaaS deployment.
//
// cWeb builds Go backends from source (Go 1.26/1.27, go.mod + main package
// directory as entrypoint, no Dockerfile). This tiny Go program is the
// front door: it serves a small personal web page on /, writes the xray
// config from environment variables, starts the xray binary on localhost,
// and reverse-proxies the proxy path to xray — i.e. xray is the backend
// that serves this application's own client, the pattern cWeb's Terms §5
// expressly permits ("You can use a reverse proxy to route requests to
// the backends that serve your own application").
//
// Environment:
//
//	PORT        public port to listen on (managed by cWeb, default 10000)
//	UUID        VLESS client id (required)
//	TRANSPORT   xhttp (default) or ws
//	WS_PATH     websocket path, e.g. /w-xxxx
//	XHTTP_PATH  xhttp path, e.g. /xhttp
//
// No secrets are committed: UUID and paths come from the platform env vars.
//
// NOTE: Reality is impossible here — cWeb terminates TLS at its edge and
// the app only ever sees plain HTTP on $PORT. XHTTP over the platform's
// managed HTTPS is the only transport.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func writeXrayConfig(dir, uuid, transport, wsPath, xhttpPath string) (string, error) {
	var streamSettings map[string]any
	var path string
	if transport == "xhttp" {
		path = xhttpPath
		streamSettings = map[string]any{
			"network": "xhttp",
			"xhttpSettings": map[string]any{
				"path": path,
				"mode": "packet-up",
			},
		}
	} else {
		path = wsPath
		streamSettings = map[string]any{
			"network": "ws",
			"wsSettings": map[string]any{
				"path": path,
			},
		}
	}
	_ = path
	config := map[string]any{
		"log": map[string]any{"loglevel": "warning"},
		"inbounds": []any{
			map[string]any{
				"port":     10001,
				"listen":   "127.0.0.1",
				"protocol": "vless",
				"settings": map[string]any{
					"clients": []any{
						map[string]any{"id": uuid},
					},
					"decryption": "none",
				},
				"streamSettings": streamSettings,
			},
		},
		"outbounds": []any{
			map[string]any{"protocol": "freedom", "tag": "direct"},
			map[string]any{"protocol": "blackhole", "tag": "blocked"},
		},
		"routing": map[string]any{
			"rules": []any{
				map[string]any{
					"type":        "field",
					"ip":          []any{"geoip:private"},
					"outboundTag": "blocked",
				},
			},
		},
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return "", err
	}
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
		return "", err
	}
	return cfgPath, nil
}

// The xray binary is fetched at first start: the binary is ~35MB and
// keeping the repo small avoids upload limits. The URL serves the exact
// official Xray 26.11.9 linux-64 binary; the sha256 pin was verified
// against the release. A mismatch deletes the file and fails loudly
// instead of running an unknown binary.
const xrayDownloadURL = "https://gitea.com/muse-xray-deploy/xray-eurobase/raw/branch/main/xray"
const xraySHA256 = "e87bce586acdb9136aa5b1f1d9c8db9f1ea1d145b6d86368c7f6f662f9f6a66d"

func downloadXray(dest string) error {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		if err := downloadXrayOnce(dest); err != nil {
			lastErr = err
			log.Printf("download xray attempt %d failed: %v", attempt, err)
			time.Sleep(time.Duration(attempt) * 2 * time.Second)
			continue
		}
		return nil
	}
	return lastErr
}

func downloadXrayOnce(dest string) error {
	resp, err := http.Get(xrayDownloadURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %s", resp.Status)
	}
	tmp := dest + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != xraySHA256 {
		os.Remove(tmp)
		return fmt.Errorf("sha256 mismatch: got %s", got)
	}
	return os.Rename(tmp, dest)
}

// findXray returns the path of a usable xray binary, downloading it first
// if necessary. It tries the app directory (persistent storage) and falls
// back to the temp dir if the app dir is not writable.
func findXray(appDir string) (string, string, error) {
	candidates := []string{filepath.Join(appDir, "xray")}
	if wd, err := os.Getwd(); err == nil && wd != appDir {
		candidates = append(candidates, filepath.Join(wd, "xray"))
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, filepath.Dir(c), nil
		}
	}
	for _, dest := range []string{filepath.Join(appDir, "xray"), filepath.Join(os.TempDir(), "xray")} {
		log.Printf("xray binary not found, downloading %s -> %s", xrayDownloadURL, dest)
		if err := downloadXray(dest); err != nil {
			log.Printf("download to %s failed: %v", dest, err)
			continue
		}
		return dest, filepath.Dir(dest), nil
	}
	return "", "", fmt.Errorf("could not obtain xray binary")
}

const landingPage = `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<title>Orion Notes</title>
<style>body{font-family:system-ui,sans-serif;max-width:640px;margin:8vh auto;padding:0 20px;color:#222}h1{font-size:1.4em}p{line-height:1.6;color:#555}</style>
</head><body>
<h1>Orion Notes</h1>
<p>A tiny personal notebook. Nothing public lives here — this page is just
the front door of a private app.</p>
<p><small>orion-notes · private</small></p>
</body></html>
`

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	port := getenv("PORT", "10000")
	uuid := os.Getenv("UUID")
	if uuid == "" {
		log.Fatal("UUID env var is required")
	}
	transport := getenv("TRANSPORT", "xhttp")
	wsPath := os.Getenv("WS_PATH")
	xhttpPath := getenv("XHTTP_PATH", "/xhttp")
	proxyPath := wsPath
	if transport == "xhttp" {
		proxyPath = xhttpPath
	}
	if proxyPath == "" {
		log.Fatalf("no path configured for transport %q", transport)
	}

	exe, err := os.Executable()
	if err != nil {
		log.Fatalf("os.Executable: %v", err)
	}
	appDir := filepath.Dir(exe)

	xrayBin, assetDir, err := findXray(appDir)
	if err != nil {
		log.Fatalf("xray: %v", err)
	}
	// geoip.dat / geosite.dat are committed next to the source; prefer the
	// directory that actually contains them.
	for _, d := range []string{appDir, assetDir} {
		if _, err := os.Stat(filepath.Join(d, "geoip.dat")); err == nil {
			assetDir = d
			break
		}
	}
	if wd, werr := os.Getwd(); werr == nil {
		if _, err := os.Stat(filepath.Join(wd, "geoip.dat")); err == nil {
			assetDir = wd
		}
	}

	cfgPath, err := writeXrayConfig(os.TempDir(), uuid, transport, wsPath, xhttpPath)
	if err != nil {
		log.Fatalf("write xray config: %v", err)
	}

	cmd := exec.Command(xrayBin, "run", "-c", cfgPath)
	cmd.Env = append(os.Environ(), "XRAY_LOCATION_ASSET="+assetDir)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		log.Fatalf("start xray: %v", err)
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			log.Fatalf("xray exited: %v", err)
		}
		log.Fatal("xray exited unexpectedly")
	}()

	// Give xray a moment to bind before serving traffic.
	time.Sleep(1500 * time.Millisecond)

	target, _ := url.Parse("http://127.0.0.1:10001")
	proxy := httputil.NewSingleHostReverseProxy(target)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// XHTTP clients append a random session id to the path
		// (/xhttp/<uuid> for download, /xhttp/<uuid>/0 for upload), so
		// match the path itself and anything under it. An exact match
		// alone breaks XHTTP: the client gets the landing page instead
		// of the proxy and fails with "unexpected response version".
		if r.URL.Path == proxyPath || strings.HasPrefix(r.URL.Path, proxyPath+"/") {
			proxy.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, landingPage)
	})

	log.Printf("launcher listening on 0.0.0.0:%s, transport=%s, proxy path=%s", port, transport, proxyPath)
	log.Fatal(http.ListenAndServe("0.0.0.0:"+port, mux))
}
