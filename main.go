package main

import (
	"bufio"
	"bytes"
	"context"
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

const version = "0.3.1"

type config struct {
	Version          int       `json:"version"`
	HouseURL         string    `json:"house_url"`
	NodeID           string    `json:"node_id"`
	NodeToken        string    `json:"node_token"`
	NodeName         string    `json:"node_name"`
	PairedAt         time.Time `json:"paired_at"`
	HeartbeatSeconds int       `json:"heartbeat_seconds"`
}

type capabilities struct {
	CPU struct {
		LogicalProcessors int    `json:"logical_processors"`
		Architecture      string `json:"architecture,omitempty"`
		Model             string `json:"model,omitempty"`
	} `json:"cpu"`
	Memory   memoryInfo  `json:"memory"`
	GPU      gpuInfo     `json:"gpu"`
	Compute  computeInfo `json:"compute"`
	Runtimes struct {
		House houseRuntimeInfo `json:"house"`
	} `json:"runtimes"`
}

type memoryInfo struct {
	Status         string `json:"status"`
	TotalBytes     uint64 `json:"total_bytes,omitempty"`
	AvailableBytes uint64 `json:"available_bytes,omitempty"`
}

type gpuInfo struct {
	Status  string      `json:"status"`
	Source  string      `json:"source"`
	Devices []gpuDevice `json:"devices"`
}

type gpuDevice struct {
	Name               string   `json:"name"`
	Vendor             string   `json:"vendor,omitempty"`
	VendorID           string   `json:"vendor_id,omitempty"`
	DeviceID           string   `json:"device_id,omitempty"`
	Driver             string   `json:"driver,omitempty"`
	DriverVersion      string   `json:"driver_version,omitempty"`
	Backends           []string `json:"backends,omitempty"`
	MemoryTotalBytes   uint64   `json:"memory_total_bytes,omitempty"`
	MemoryFreeBytes    uint64   `json:"memory_free_bytes,omitempty"`
	MemoryUsedBytes    uint64   `json:"memory_used_bytes,omitempty"`
	UtilizationPercent *float64 `json:"utilization_percent,omitempty"`
	TemperatureCelsius *float64 `json:"temperature_celsius,omitempty"`
}

type computeInfo struct {
	AvailableBackends []string `json:"available_backends"`
}

type enrollmentRequest struct {
	EnrollmentKey string         `json:"enrollment_key"`
	Node          enrollmentNode `json:"node"`
}

type enrollmentNode struct {
	Name          string       `json:"name"`
	WorkerVersion string       `json:"worker_version"`
	Platform      string       `json:"platform"`
	Architecture  string       `json:"architecture"`
	Availability  string       `json:"availability"`
	Capabilities  capabilities `json:"capabilities"`
}

type enrollmentResponse struct {
	NodeID           string `json:"node_id"`
	NodeToken        string `json:"node_token"`
	HeartbeatSeconds int    `json:"heartbeat_interval_seconds"`
}

type apiClient struct {
	base     string
	token    string
	nodeID   string
	http     *http.Client
	longHTTP *http.Client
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
	case "models":
		return listWorkerHouseModels()
	case "install":
		return installWorkerHouseModelCommand(args[1:])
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
	fmt.Fprintln(w, "  house-worker models")
	fmt.Fprintln(w, "  house-worker install --model MODEL")
	fmt.Fprintln(w, "  house-worker forget")
	fmt.Fprintln(w, "  house-worker version")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Pairing uses a one-time Model Space enrollment key, never a House owner key.")
	fmt.Fprintln(w, "The worker brings a House-managed inference runtime; no separate Ollama installation is required.")
	fmt.Fprintln(w, "It maintains a persistent outbound connection and executes only House-supplied inference jobs.")
	fmt.Fprintln(w, "Use 'house-worker models' to list House models and 'house-worker install --model MODEL' to transfer one with SHA-256 verification and resume support.")
}

func pair(args []string) error {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	house := fs.String("house", "", "House server URL")
	name := fs.String("name", "", "display name for this node")
	keyFile := fs.String("key-file", "", "read one-time enrollment key from a private file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("pair does not accept positional arguments")
	}

	store, err := configPath()
	if err != nil {
		return err
	}
	if _, err := loadConfig(store); err == nil {
		return errors.New("this worker is already paired; run 'house-worker status' or 'house-worker forget' first")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read worker configuration: %w", err)
	}
	reader := bufio.NewReader(os.Stdin)
	if strings.TrimSpace(*house) == "" {
		*house, err = prompt(reader, "House address (for example https://house.example.com:8000): ")
		if err != nil {
			return err
		}
	}
	if strings.TrimSpace(*name) == "" {
		*name, err = prompt(reader, "Name for this compute node: ")
		if err != nil {
			return err
		}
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
	if err != nil {
		return fmt.Errorf("read enrollment key: %w", err)
	}
	if strings.TrimSpace(key) == "" || len(key) > 4096 {
		return errors.New("enrollment key must contain 1–4096 characters")
	}
	base, err := validateHouseURL(*house)
	if err != nil {
		return err
	}

	caps := collectCapabilities(nil)
	api := newAPIClient(base, "")
	var enrolled enrollmentResponse
	if err := api.do(context.Background(), http.MethodPost, "/api/v1/model-space/enroll", enrollmentRequest{
		EnrollmentKey: strings.TrimSpace(key),
		Node: enrollmentNode{
			Name: *name, WorkerVersion: version, Platform: runtime.GOOS,
			Architecture: runtime.GOARCH, Availability: "available", Capabilities: caps,
		},
	}, &enrolled); err != nil {
		return fmt.Errorf("pair with House: %w", err)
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
	fmt.Printf("Credential saved in your user config directory. Run 'house-worker run' to connect and provide inference compute.\n")
	return nil
}

func listWorkerHouseModels() error {
	api, err := pairedWorkerAPI()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	models, err := listHouseModels(ctx, api)
	if err != nil {
		return fmt.Errorf("list House-managed models: %w", err)
	}
	if len(models) == 0 {
		fmt.Println("House has no installed models available for transfer.")
		return nil
	}
	fmt.Println("Models installed in House and available to this worker:")
	for _, model := range models {
		size := "size unknown"
		if model.SizeBytes > 0 {
			size = formatTransferBytes(int64(model.SizeBytes))
		}
		fmt.Printf("  %-32s %s\n", model.Name, size)
	}
	return nil
}

func installWorkerHouseModelCommand(args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	model := fs.String("model", "", "exact installed House model name to transfer")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("install does not accept positional arguments; use --model MODEL")
	}
	if strings.TrimSpace(*model) == "" {
		return errors.New("install requires --model MODEL")
	}
	api, err := pairedWorkerAPI()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return installHouseModel(ctx, api, *model, os.Stdout)
}

func runWorker() error {
	path, err := configPath()
	if err != nil {
		return err
	}
	cfg, err := loadConfig(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("not paired with a House server; run 'house-worker pair' first")
		}
		return fmt.Errorf("load worker configuration: %w", err)
	}

	api := newAPIClient(cfg.HouseURL, cfg.NodeToken)
	api.nodeID = cfg.NodeID
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	fmt.Printf("Worker %q starting its House-managed runtime.\n", cfg.NodeName)
	runtimeEngine, err := ensureHouseRuntime(ctx, api)
	if err != nil {
		return fmt.Errorf("provision House inference runtime: %w", err)
	}
	if err := runtimeEngine.start(ctx); err != nil {
		return fmt.Errorf("start House inference runtime: %w", err)
	}
	defer func() {
		if err := runtimeEngine.stop(); err != nil {
			fmt.Fprintln(os.Stderr, "house-worker: runtime shutdown:", err)
		}
	}()

	fmt.Printf("Worker %q connected to House. Press Ctrl+C to stop.\n", cfg.NodeName)
	return workerConnectionLoop(ctx, api, cfg, runtimeEngine)
}

func status() error {
	path, err := configPath()
	if err != nil {
		return err
	}
	cfg, err := loadConfig(path)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Println("Not paired with a House server.")
		return nil
	}
	if err != nil {
		return err
	}
	fmt.Printf("Paired: yes\nHouse: %s\nNode: %s (%s)\nPaired at: %s\n",
		cfg.HouseURL, cfg.NodeName, cfg.NodeID, cfg.PairedAt.Format(time.RFC3339))
	fmt.Println("Paired but not connected. Run 'house-worker run' to start the House-managed runtime and provide inference compute.")
	return nil
}

func forget() error {
	path, err := configPath()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fmt.Println("Local worker credential removed. This does not revoke the node on House; revoke it in Model Space as well.")
	return nil
}

func prompt(r *bufio.Reader, label string) (string, error) {
	fmt.Fprint(os.Stderr, label)
	value, err := r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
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
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("key file must be a regular file, not a symlink or special file")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return "", errors.New("key file is accessible by group or other users; restrict it to the current user")
	}
	if info.Size() > 4096 {
		return "", errors.New("key file exceeds 4096 bytes")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func validateHouseURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("invalid House URL: %w", err)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("House URL cannot contain credentials, a query, or a fragment")
	}
	if u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("House URL must use https (http is allowed only for loopback development)")
	}
	if u.Scheme == "http" {
		host := strings.Trim(u.Hostname(), "[]")
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", errors.New("plain HTTP is allowed only for localhost or a loopback IP; use HTTPS for remote House servers")
		}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return strings.TrimRight(u.String(), "/"), nil
}

func validBearer(s string) bool {
	if len(s) < 24 || len(s) > 4096 {
		return false
	}
	for _, r := range s {
		if r <= 32 || r >= 127 {
			return false
		}
	}
	return true
}

func normalizeInterval(seconds int) int {
	if seconds < 10 {
		return 30
	}
	if seconds > 300 {
		return 300
	}
	return seconds
}

type httpStatusError struct {
	StatusCode int
	Body       string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("House returned HTTP %d: %s", e.StatusCode, e.Body)
}

func newAPIClient(base, token string) *apiClient {
	transport := &http.Transport{Proxy: nil, MaxIdleConns: 4, IdleConnTimeout: 30 * time.Second}
	checkRedirect := func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return &apiClient{
		base:  strings.TrimRight(base, "/"),
		token: token,
		http: &http.Client{
			Transport:     transport,
			Timeout:       15 * time.Second,
			CheckRedirect: checkRedirect,
		},
		longHTTP: &http.Client{
			Transport:     transport,
			Timeout:       0,
			CheckRedirect: checkRedirect,
		},
	}
}

func (c *apiClient) doLong(ctx context.Context, method, path string, body any, out any) error {
	return c.doWithClient(ctx, method, path, body, out, c.longHTTP)
}

func (c *apiClient) do(ctx context.Context, method, path string, body any, out any) error {
	return c.doWithClient(ctx, method, path, body, out, c.http)
}

func (c *apiClient) doWithClient(ctx context.Context, method, path string, body any, out any, client *http.Client) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s := strings.TrimSpace(string(data))
		if len(s) > 240 {
			s = s[:240]
		}
		return &httpStatusError{StatusCode: resp.StatusCode, Body: s}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode House response: %w", err)
		}
	}
	return nil
}

func configPath() (string, error) {
	if override := os.Getenv("HOUSE_WORKER_CONFIG_DIR"); override != "" {
		return filepath.Join(override, "config.json"), nil
	}
	root, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "house-worker", "config.json"), nil
}

func loadConfig(path string) (config, error) {
	var cfg config
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if len(b) > 64*1024 {
		return cfg, errors.New("worker config is unexpectedly large")
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, err
	}
	if cfg.Version != 1 || cfg.NodeID == "" || !validBearer(cfg.NodeToken) {
		return cfg, errors.New("worker config is invalid; run 'house-worker forget' and pair again")
	}
	if _, err := validateHouseURL(cfg.HouseURL); err != nil {
		return cfg, fmt.Errorf("worker config House URL: %w", err)
	}
	return cfg, nil
}

func saveConfig(path string, cfg config) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0700); err != nil {
			return err
		}
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0600); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tmp, 0600); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	return os.Rename(tmp, path)
}

func collectCapabilities(runtimeEngine *houseRuntime) capabilities {
	var c capabilities
	c.CPU.LogicalProcessors = runtime.NumCPU()
	c.CPU.Architecture = runtime.GOARCH
	c.CPU.Model = collectCPUModel()
	c.Memory = collectMemory()
	c.GPU = collectGPU()
	c.Compute = collectComputeBackends(c.GPU)
	c.Runtimes.House = houseRuntimeInfo{
		Status:          "unavailable",
		Engine:          "house-ollama",
		InstalledModels: []houseModel{},
		LoadedModels:    []houseLoadedModel{},
	}
	if runtimeEngine != nil {
		if info, err := runtimeEngine.info(context.Background()); err == nil {
			info.Backend = runtimeEngine.manifest.Backend
			c.Runtimes.House = info
		}
	}
	return c
}

func collectMemory() memoryInfo {
	switch runtime.GOOS {
	case "linux":
		data, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			break
		}
		values := map[string]uint64{}
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Fields(line)
			if len(f) >= 2 {
				if n, e := strconv.ParseUint(f[1], 10, 64); e == nil {
					values[strings.TrimSuffix(f[0], ":")] = n * 1024
				}
			}
		}
		if values["MemTotal"] > 0 {
			avail := values["MemAvailable"]
			return memoryInfo{Status: "available", TotalBytes: values["MemTotal"], AvailableBytes: avail}
		}
	case "darwin":
		total, err := commandNumber("sysctl", "-n", "hw.memsize")
		if err != nil {
			break
		}
		return memoryInfo{Status: "available", TotalBytes: total}
	case "windows":
		script := "[Console]::Write(('{0}|{1}' -f (Get-CimInstance Win32_OperatingSystem).TotalVisibleMemorySize,(Get-CimInstance Win32_OperatingSystem).FreePhysicalMemory))"
		out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output()
		if err == nil {
			p := strings.Split(strings.TrimSpace(string(out)), "|")
			if len(p) == 2 {
				total, e1 := strconv.ParseUint(p[0], 10, 64)
				free, e2 := strconv.ParseUint(p[1], 10, 64)
				if e1 == nil && e2 == nil && total > 0 {
					return memoryInfo{Status: "available", TotalBytes: total * 1024, AvailableBytes: free * 1024}
				}
			}
		}
	}
	return memoryInfo{Status: "unknown"}
}

func commandNumber(name string, args ...string) (uint64, error) {
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
}
