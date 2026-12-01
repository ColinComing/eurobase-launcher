// Launcher for the Eurobase PaaS deployment.
//
// Eurobase builds only with Paketo buildpacks (no Dockerfile, no container
// image deploy), so this tiny Go program is the front door: it writes the
// xray config from environment variables, starts the committed xray binary
// on localhost, and serves the public port itself — the proxy path is
// reverse-proxied to xray, every other path (including the platform health
// check on /) answers 200 "OK".
//
// Environment:
//
//	PORT        public port to listen on (default 10000)
//	UUID        VLESS client id (required)
//	TRANSPORT   ws (default) or xhttp
//	WS_PATH     websocket path, e.g. /w-xxxx
//	XHTTP_PATH  xhttp path, e.g. /x-xxxx
//
// No secrets are committed: UUID and paths come from the platform env vars.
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

// The xray binary is fetched at first start because GitHub's web upload
// caps files at 25MB and the binary is ~35MB. The URL serves the exact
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

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	port := getenv("PORT", "10000")
	uuid := os.Getenv("UUID")
	if uuid == "" {
		log.Fatal("UUID env var is required")
	}
	transport := getenv("TRANSPORT", "ws")
	wsPath := os.Getenv("WS_PATH")
	xhttpPath := os.Getenv("XHTTP_PATH")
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
	xrayBin := filepath.Join(appDir, "xray")
	if _, err := os.Stat(xrayBin); err != nil {
		// Fall back to the working directory (Paketo may place files there).
		if wd, werr := os.Getwd(); werr == nil {
			alt := filepath.Join(wd, "xray")
			if _, serr := os.Stat(alt); serr == nil {
				xrayBin = alt
				appDir = wd
			}
		}
	}
	if _, err := os.Stat(xrayBin); err != nil {
		// No committed binary (GitHub web upload caps files at 25MB):
		// fetch the verified xray binary at first start.
		wd, werr := os.Getwd()
		if werr != nil {
			log.Fatalf("getwd: %v", werr)
		}
		dest := filepath.Join(wd, "xray")
		log.Printf("xray binary not found, downloading %s", xrayDownloadURL)
		if err := downloadXray(dest); err != nil {
			log.Fatalf("download xray: %v", err)
		}
		xrayBin = dest
		appDir = wd
	}

	cfgPath, err := writeXrayConfig(os.TempDir(), uuid, transport, wsPath, xhttpPath)
	if err != nil {
		log.Fatalf("write xray config: %v", err)
	}

	cmd := exec.Command(xrayBin, "run", "-c", cfgPath)
	cmd.Env = append(os.Environ(), "XRAY_LOCATION_ASSET="+appDir)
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
		// alone breaks XHTTP: the client gets the "OK" fallback instead
		// of the proxy and fails with "unexpected response version".
		if r.URL.Path == proxyPath || strings.HasPrefix(r.URL.Path, proxyPath+"/") {
			proxy.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "OK")
	})

	log.Printf("launcher listening on :%s, transport=%s, proxy path=%s", port, transport, proxyPath)
	log.Fatal(http.ListenAndServe(":"+port, mux))
}
