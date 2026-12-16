package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const version = "0.1.0"
const ollamaURL = "http://127.0.0.1:11434"

type config struct {
	Version int    `json:"version"`
	HouseURL string `json:"house_url"`
	NodeID string `json:"node_id"`
	NodeToken string `json:"node_token"`
	NodeName string `json:"node_name"`
	PairedAt time.Time `json:"paired_at"`
	HeartbeatSeconds int `json:"heartbeat_seconds"`
}

type capabilities struct {
	CPU struct {
		LogicalProcessors int `json:"logical_processors"`
	} `json:"cpu"`
	Memory memoryInfo `json:"memory"`
	GPU gpuInfo `json:"gpu"`
	Runtimes struct {
		Ollama ollamaInfo `json:"ollama"`
	} `json:"runtimes"`
}

type memoryInfo struct {
	Status string `json:"status"`
	TotalBytes uint64 `json:"total_bytes,omitempty"`
	AvailableBytes uint64 `json:"available_bytes,omitempty"`
}

type gpuInfo struct {
	Status string `json:"status"`
	Source string `json:"source"`
	Devices []gpuDevice `json:"devices"`
}

type gpuDevice struct {
	Name string `json:"name"`
	MemoryTotalBytes uint64 `json:"memory_total_bytes,omitempty"`
	MemoryFreeBytes uint64 `json:"memory_free_bytes,omitempty"`
	MemoryUsedBytes uint64 `json:"memory_used_bytes,omitempty"`
	UtilizationPercent *float64 `json:"utilization_percent"`
	TemperatureCelsius *float64 `json:"temperature_celsius"`
}

type ollamaInfo struct {
	Status string `json:"status"`
	Endpoint string `json:"endpoint"`
	Version string `json:"version,omitempty"`
	InstalledModels []ollamaModel `json:"installed_models"`
	LoadedModels []ollamaLoadedModel `json:"loaded_models"`
}

type ollamaModel struct {
	Name string `json:"name"`
	SizeBytes uint64 `json:"size_bytes"`
}

type ollamaLoadedModel struct {
	Name string `json:"name"`
	VRAMBytes uint64 `json:"size_vram_bytes"`
	ContextLength uint64 `json:"context_length"`
}

type enrollmentRequest struct {
	EnrollmentKey string `json:"enrollment_key"`
	Node enrollmentNode `json:"node"`
}

type enrollmentNode struct {
	Name string `json:"name"`
	WorkerVersion string `json:"worker_version"`
	Platform string `json:"platform"`
	Architecture string `json:"architecture"`
	Availability string `json:"availability"`
	Capabilities capabilities `json:"capabilities"`
}

type enrollmentResponse struct {
	NodeID string `json:"node_id"`
	NodeToken string `json:"node_token"`
	HeartbeatSeconds int `json:"heartbeat_interval_seconds"`
}

type heartbeatRequest struct {
	WorkerVersion string `json:"worker_version"`
	ObservedAt time.Time `json:"observed_at"`
	Availability string `json:"availability"`
	ActiveJobs int `json:"active_jobs"`
	Capabilities capabilities `json:"capabilities"`
}

type heartbeatResponse struct {
	Enabled *bool `json:"enabled"`
	HeartbeatSeconds int `json:"heartbeat_interval_seconds"`
}

type apiClient struct {
	base string
	token string
	http *http.Client
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "house-worker:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		usage(os.Stdout)
		return nil
	}
	switch args[0] {
	case "version", "--version", "-version":
		fmt.Printf("house-worker %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
		return nil
	case "pair":
		return pair(args[1:])
	case "status":
		return status()
	case "forget":
		return forget()
	case "run":
		return runWorker()
	default:
		return fmt.Errorf("unknown command %q; run 'house-worker help'", args[0])
	}
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "House Worker — contribute an opted-in machine to House Model Space")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  house-worker pair [--house URL] [--name NAME] [--key-file PATH]")
	fmt.Fprintln(w, "  house-worker run")
	fmt.Fprintln(w, "  house-worker status")
	fmt.Fprintln(w, "  house-worker forget")
	fmt.Fprintln(w, "  house-worker version")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Pairing uses a one-time Model Space enrollment key, never a House owner key.")
	fmt.Fprintln(w, "This release reports resources and heartbeats; it does not execute remote jobs.")
}

func pair(args []string) error {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	house := fs.String("house", "", "House server URL")
	name := fs.String("name", "", "display name for this node")
	keyFile := fs.String("key-file", "", "read one-time enrollment key from a private file")
	if err := fs.Parse(args); err != nil { return err }
	if fs.NArg() != 0 { return errors.New("pair does not accept positional arguments") }

	store, err := configPath()
	if err != nil { return err }
	if _, err := loadConfig(store); err == nil {
		return errors.New("this worker is already paired; run 'house-worker status' or 'house-worker forget' first")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read worker configuration: %w", err)
	}
	reader := bufio.NewReader(os.Stdin)
	if strings.TrimSpace(*house) == "" {
		*house, err = prompt(reader, "House address (for example https://house.example.com:8000): ")
		if err != nil { return err }
	}
	if strings.TrimSpace(*name) == "" {
		*name, err = prompt(reader, "Name for this compute node: ")
		if err != nil { return err }
	}
	*name = strings.TrimSpace(*name)
	if *name == "" || len(*name) > 128 {
		return errors.New("node name must contain 1–128 characters")
	}
	if strings.IndexFunc(*name, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return errors.New("node name contains a control character")
	}
	key := ""
	if strings.TrimSpace(*keyFile) != "" {
		key, err = readKeyFile(*keyFile)
	} else {
		key, err = readHiddenSecret(reader)
	}
	if err != nil { return fmt.Errorf("read enrollment key: %w", err) }
	if strings.TrimSpace(key) == "" || len(key) > 4096 {
		return errors.New("enrollment key must contain 1–4096 characters")
	}
	base, err := validateHouseURL(*house)
	if err != nil { return err }

	caps := collectCapabilities()
	api := newAPIClient(base, "")
	var enrolled enrollmentResponse
	if err := api.do(context.Background(), http.MethodPost, "/api/v1/model-space/enroll", enrollmentRequest{
		EnrollmentKey: strings.TrimSpace(key),
		Node: enrollmentNode{
			Name: *name, WorkerVersion: version, Platform: runtime.GOOS,
			Architecture: runtime.GOARCH, Availability: "available", Capabilities: caps,
		},
	}, &enrolled); err != nil {
		return fmt.Errorf("pair with House: %w (the matching Model Space enrollment API must be installed on the House server)", err)
	}
	if enrolled.NodeID == "" || !validBearer(enrolled.NodeToken) {
		return errors.New("House returned an invalid node identity or credential")
	}
	cfg := config{Version: 1, HouseURL: base, NodeID: enrolled.NodeID, NodeToken: enrolled.NodeToken,
		NodeName: *name, PairedAt: time.Now().UTC(), HeartbeatSeconds: normalizeInterval(enrolled.HeartbeatSeconds)}
	if err := saveConfig(store, cfg); err != nil {
		return fmt.Errorf("House accepted pairing but local credential storage failed; revoke this node in House before retrying: %w", err)
	}
	fmt.Printf("Paired with House as %q (node %s).\n", cfg.NodeName, cfg.NodeID)
	fmt.Printf("Credential saved in your user config directory. Run 'house-worker run' to report resources.\n")
	return nil
}

func runWorker() error {
	path, err := configPath()
	if err != nil { return err }
	cfg, err := loadConfig(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) { return errors.New("not paired with a House server; run 'house-worker pair' first") }
		return fmt.Errorf("load worker configuration: %w", err)
	}
	api := newAPIClient(cfg.HouseURL, cfg.NodeToken)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	fmt.Printf("Worker %q connected to House. Press Ctrl+C to stop.\n", cfg.NodeName)
	return heartbeatLoop(ctx, api, cfg)
}

func heartbeatLoop(ctx context.Context, api *apiClient, cfg config) error {
	backoff := 5 * time.Second
	interval := time.Duration(normalizeInterval(cfg.HeartbeatSeconds)) * time.Second
	for {
		req := heartbeatRequest{WorkerVersion: version, ObservedAt: time.Now().UTC(),
			Availability: "available", ActiveJobs: 0, Capabilities: collectCapabilities()}
		var response heartbeatResponse
		err := api.do(ctx, http.MethodPost, "/api/v1/model-space/nodes/"+url.PathEscape(cfg.NodeID)+"/heartbeat", req, &response)
		if err == nil {
			backoff = 5 * time.Second
			if response.Enabled != nil && !*response.Enabled {
				fmt.Println("House disabled this node; stopping resource reporting.")
				return nil
			}
			if response.HeartbeatSeconds != 0 {
				interval = time.Duration(normalizeInterval(response.HeartbeatSeconds)) * time.Second
			}
			fmt.Printf("Heartbeat accepted · %s · next in %s\n", time.Now().Format(time.RFC3339), interval)
		} else {
			var statusErr *httpStatusError
			if errors.As(err, &statusErr) && (statusErr.StatusCode == 401 || statusErr.StatusCode == 403 || statusErr.StatusCode == 404) {
				return fmt.Errorf("House rejected this node credential or node is unavailable (HTTP %d); stopping. Re-pair only after checking Model Space", statusErr.StatusCode)
			}
			fmt.Fprintf(os.Stderr, "Heartbeat failed: %v · retrying in %s\n", err, backoff)
			interval = backoff
			backoff *= 2
			if backoff > 60*time.Second { backoff = 60 * time.Second }
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			if !timer.Stop() { <-timer.C }
			fmt.Println("Worker stopped.")
			return nil
		case <-timer.C:
		}
	}
}

func status() error {
	path, err := configPath()
	if err != nil { return err }
	cfg, err := loadConfig(path)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Println("Not paired with a House server.")
		return nil
	}
	if err != nil { return err }
	fmt.Printf("Paired: yes\nHouse: %s\nNode: %s (%s)\nPaired at: %s\n",
		cfg.HouseURL, cfg.NodeName, cfg.NodeID, cfg.PairedAt.Format(time.RFC3339))
	fmt.Println("Status is local only; use 'house-worker run' to send a heartbeat.")
	return nil
}

func forget() error {
	path, err := configPath()
	if err != nil { return err }
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) { return err }
	fmt.Println("Local worker credential removed. This does not revoke the node on House; revoke it in Model Space as well.")
	return nil
}

func prompt(r *bufio.Reader, label string) (string, error) {
	fmt.Fprint(os.Stderr, label)
	value, err := r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) { return "", err }
	return strings.TrimSpace(value), nil
}

func readHiddenSecret(r *bufio.Reader) (string, error) {
	if runtime.GOOS == "windows" {
		script := "$s=Read-Host 'One-time enrollment key' -AsSecureString; $b=[Runtime.InteropServices.Marshal]::SecureStringToBSTR($s); try {[Runtime.InteropServices.Marshal]::PtrToStringBSTR($b)} finally {[Runtime.InteropServices.Marshal]::ZeroFreeBSTR($b)}"
		out, err := exec.Command("powershell", "-NoProfile", "-Command", script).Output()
		return strings.TrimSpace(string(out)), err
	}
	cmd0 := exec.Command("stty", "-g")
	cmd0.Stdin = os.Stdin
	old, err := cmd0.Output()
	if err != nil {
		return "", errors.New("hidden terminal input unavailable; use --key-file with a private file")
	}
	cmd1 := exec.Command("stty", "-echo")
	cmd1.Stdin = os.Stdin
	if err := cmd1.Run(); err != nil {
		return "", err
	}
	defer func() {
		cmd := exec.Command("stty", strings.TrimSpace(string(old)))
		cmd.Stdin = os.Stdin
		_ = cmd.Run()
	}()
	fmt.Fprint(os.Stderr, "One-time enrollment key: ")
	value, readErr := r.ReadString('\n')
	fmt.Fprintln(os.Stderr)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return "", readErr
	}
	return strings.TrimSpace(value), nil
}

func readKeyFile(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil { return "", err }
	if !info.Mode().IsRegular() { return "", errors.New("key file must be a regular file, not a symlink or special file") }
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return "", errors.New("key file is accessible by group or other users; restrict it to the current user")
	}
	if info.Size() > 4096 { return "", errors.New("key file exceeds 4096 bytes") }
	b, err := os.ReadFile(path)
	if err != nil { return "", err }
	return strings.TrimSpace(string(b)), nil
}

func validateHouseURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil { return "", fmt.Errorf("invalid House URL: %w", err) }
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" { return "", errors.New("House URL cannot contain credentials, a query, or a fragment") }
	if u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") { return "", errors.New("House URL must use https (http is allowed only for loopback development)") }
	if u.Scheme == "http" {
		host := strings.Trim(u.Hostname(), "[]")
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) { return "", errors.New("plain HTTP is allowed only for localhost or a loopback IP; use HTTPS for remote House servers") }
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return strings.TrimRight(u.String(), "/"), nil
}

func validBearer(s string) bool {
	if len(s) < 24 || len(s) > 4096 { return false }
	for _, r := range s { if r <= 32 || r >= 127 { return false } }
	return true
}

func normalizeInterval(seconds int) int {
	if seconds < 10 { return 30 }
	if seconds > 300 { return 300 }
	return seconds
}

type httpStatusError struct { StatusCode int; Body string }
func (e *httpStatusError) Error() string { return fmt.Sprintf("House returned HTTP %d: %s", e.StatusCode, e.Body) }

func newAPIClient(base, token string) *apiClient {
	transport := &http.Transport{Proxy: nil, MaxIdleConns: 4, IdleConnTimeout: 30 * time.Second}
	return &apiClient{base: strings.TrimRight(base, "/"), token: token, http: &http.Client{
		Transport: transport, Timeout: 15 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *apiClient) do(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body); if err != nil { return err }
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil { return err }
	req.Header.Set("Accept", "application/json")
	if body != nil { req.Header.Set("Content-Type", "application/json") }
	if c.token != "" { req.Header.Set("Authorization", "Bearer "+c.token) }
	resp, err := c.http.Do(req)
	if err != nil { return err }
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil { return err }
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s := strings.TrimSpace(string(data))
		if len(s) > 240 { s = s[:240] }
		return &httpStatusError{StatusCode: resp.StatusCode, Body: s}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil { return fmt.Errorf("decode House response: %w", err) }
	}
	return nil
}

func configPath() (string, error) {
	if override := os.Getenv("HOUSE_WORKER_CONFIG_DIR"); override != "" { return filepath.Join(override, "config.json"), nil }
	root, err := os.UserConfigDir()
	if err != nil { return "", err }
	return filepath.Join(root, "house-worker", "config.json"), nil
}

func loadConfig(path string) (config, error) {
	var cfg config
	b, err := os.ReadFile(path)
	if err != nil { return cfg, err }
	if len(b) > 64*1024 { return cfg, errors.New("worker config is unexpectedly large") }
	if err := json.Unmarshal(b, &cfg); err != nil { return cfg, err }
	if cfg.Version != 1 || cfg.NodeID == "" || !validBearer(cfg.NodeToken) { return cfg, errors.New("worker config is invalid; run 'house-worker forget' and pair again") }
	if _, err := validateHouseURL(cfg.HouseURL); err != nil { return cfg, fmt.Errorf("worker config House URL: %w", err) }
	return cfg, nil
}

func saveConfig(path string, cfg config) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil { return err }
	if runtime.GOOS != "windows" { if err := os.Chmod(dir, 0700); err != nil { return err } }
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil { return err }
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0600); err != nil { return err }
	if runtime.GOOS != "windows" { if err := os.Chmod(tmp, 0600); err != nil { _ = os.Remove(tmp); return err } }
	return os.Rename(tmp, path)
}

func collectCapabilities() capabilities {
	var c capabilities
	c.CPU.LogicalProcessors = runtime.NumCPU()
	c.Memory = collectMemory()
	c.GPU = collectNVIDIA()
	c.Runtimes.Ollama = discoverOllama()
	return c
}

func collectMemory() memoryInfo {
	switch runtime.GOOS {
	case "linux":
		data, err := os.ReadFile("/proc/meminfo"); if err != nil { break }
		values := map[string]uint64{}
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Fields(line); if len(f) >= 2 {
				if n, e := strconv.ParseUint(f[1], 10, 64); e == nil { values[strings.TrimSuffix(f[0], ":")] = n*1024 }
			}
		}
		if values["MemTotal"] > 0 {
			avail := values["MemAvailable"]
			return memoryInfo{Status:"available", TotalBytes:values["MemTotal"], AvailableBytes:avail}
		}
	case "darwin":
		total, err := commandNumber("sysctl", "-n", "hw.memsize"); if err != nil { break }
		return memoryInfo{Status:"available", TotalBytes:total}
	case "windows":
		script := "[Console]::Write(('{0}|{1}' -f (Get-CimInstance Win32_OperatingSystem).TotalVisibleMemorySize,(Get-CimInstance Win32_OperatingSystem).FreePhysicalMemory))"
		out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output()
		if err == nil {
			p := strings.Split(strings.TrimSpace(string(out)), "|")
			if len(p) == 2 {
				total, e1 := strconv.ParseUint(p[0],10,64); free, e2 := strconv.ParseUint(p[1],10,64)
				if e1 == nil && e2 == nil && total > 0 { return memoryInfo{Status:"available",TotalBytes:total*1024,AvailableBytes:free*1024} }
			}
		}
	}
	return memoryInfo{Status:"unknown"}
}

func commandNumber(name string, args ...string) (uint64, error) {
	out, err := exec.Command(name,args...).Output(); if err != nil { return 0, err }
	return strconv.ParseUint(strings.TrimSpace(string(out)),10,64)
}

func collectNVIDIA() gpuInfo {
	info := gpuInfo{Status:"unknown", Source:"nvidia-smi", Devices:[]gpuDevice{}}
	out, err := exec.Command("nvidia-smi", "--query-gpu=name,memory.total,memory.free,memory.used,utilization.gpu,temperature.gpu", "--format=csv,noheader,nounits").Output()
	if err != nil { return info }
	rows, err := csv.NewReader(bytes.NewReader(out)).ReadAll()
	if err != nil || len(rows)==0 { return info }
	for _, row := range rows {
		if len(row)!=6 { continue }
		d := gpuDevice{Name:strings.TrimSpace(row[0])}
		if n,e:=strconv.ParseUint(strings.TrimSpace(row[1]),10,64); e==nil { d.MemoryTotalBytes=n*1024*1024 }
		if n,e:=strconv.ParseUint(strings.TrimSpace(row[2]),10,64); e==nil { d.MemoryFreeBytes=n*1024*1024 }
		if n,e:=strconv.ParseUint(strings.TrimSpace(row[3]),10,64); e==nil { d.MemoryUsedBytes=n*1024*1024 }
		if n,e:=strconv.ParseFloat(strings.TrimSpace(row[4]),64); e==nil && n>=0 && n<=100 { d.UtilizationPercent=&n }
		if n,e:=strconv.ParseFloat(strings.TrimSpace(row[5]),64); e==nil && n>=-20 && n<=150 { d.TemperatureCelsius=&n }
		if d.Name!="" { info.Devices=append(info.Devices,d) }
	}
	if len(info.Devices)>0 { info.Status="available" }
	return info
}

func discoverOllama() ollamaInfo {
	result := ollamaInfo{Status:"unavailable", Endpoint:ollamaURL, InstalledModels:[]ollamaModel{}, LoadedModels:[]ollamaLoadedModel{}}
	client := &http.Client{Timeout:1200*time.Millisecond, Transport:&http.Transport{Proxy:nil},
		CheckRedirect:func(_ *http.Request,_ []*http.Request)error{return http.ErrUseLastResponse}}
	get := func(path string, target any) error {
		resp,err:=client.Get(ollamaURL+path); if err!=nil{return err}; defer resp.Body.Close()
		if resp.StatusCode!=http.StatusOK{return fmt.Errorf("Ollama HTTP %d",resp.StatusCode)}
		return json.NewDecoder(io.LimitReader(resp.Body,1<<20)).Decode(target)
	}
	var v struct{Version string `json:"version"`}
	if get("/api/version",&v)!=nil{return result}
	result.Status="available"; result.Version=v.Version
	var tags struct{Models []struct{Name string `json:"name"`;Size uint64 `json:"size"`} `json:"models"`}
	if get("/api/tags",&tags)==nil { for _,m:=range tags.Models { result.InstalledModels=append(result.InstalledModels,ollamaModel{Name:m.Name,SizeBytes:m.Size}) } }
	var ps struct{Models []struct{Name string `json:"name"`;VRAM uint64 `json:"size_vram"`;Context uint64 `json:"context_length"`} `json:"models"`}
	if get("/api/ps",&ps)==nil { for _,m:=range ps.Models { result.LoadedModels=append(result.LoadedModels,ollamaLoadedModel{Name:m.Name,VRAMBytes:m.VRAM,ContextLength:m.Context}) } }
	return result
}
