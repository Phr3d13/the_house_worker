package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type runtimeFile struct {
	Path       string `json:"path"`
	SizeBytes  int64  `json:"size_bytes"`
	SHA256     string `json:"sha256"`
	Executable bool   `json:"executable"`
}

type runtimeEnvironment struct {
	NumParallel    string `json:"num_parallel"`
	ContextLength  string `json:"context_length"`
	FlashAttention string `json:"flash_attention"`
	KVCacheType    string `json:"kv_cache_type"`
}

type runtimeManifest struct {
	Success         bool               `json:"success"`
	ProtocolVersion int                `json:"protocol_version"`
	RuntimeID       string             `json:"runtime_id"`
	Engine          string             `json:"engine"`
	Backend         string             `json:"backend,omitempty"`
	RuntimeVersion  string             `json:"runtime_version,omitempty"`
	Platform        string             `json:"platform"`
	Architecture    string             `json:"architecture"`
	Entrypoint      string             `json:"entrypoint"`
	Files           []runtimeFile      `json:"files"`
	Environment     runtimeEnvironment `json:"environment"`
}

type houseModel struct {
	Name            string   `json:"name"`
	SizeBytes       uint64   `json:"size_bytes"`
	Loaded          bool     `json:"loaded"`
	Capabilities    []string `json:"capabilities"`
	InspectionError string   `json:"inspection_error,omitempty"`
}

type modelCapabilitiesCacheEntry struct {
	checkedAt       time.Time
	capabilities    []string
	inspectionError string
}

type houseLoadedModel struct {
	Name          string `json:"name"`
	VRAMBytes     uint64 `json:"vram_bytes,omitempty"`
	ContextLength uint64 `json:"context_length,omitempty"`
}

type houseRuntimeInfo struct {
	Status          string             `json:"status"`
	Engine          string             `json:"engine,omitempty"`
	Backend         string             `json:"backend,omitempty"`
	Version         string             `json:"version,omitempty"`
	InstalledModels []houseModel       `json:"installed_models"`
	LoadedModels    []houseLoadedModel `json:"loaded_models"`
}

type houseRuntime struct {
	manifest   runtimeManifest
	rootDir    string
	binaryPath string
	modelsDir  string
	baseURL    string
	version    string

	mu                     sync.Mutex
	cmd                    *exec.Cmd
	cancel                 context.CancelFunc
	done                   chan struct{}
	exitErr                error
	modelCapabilitiesCache map[string]modelCapabilitiesCacheEntry
}

type inferenceRequest struct {
	RequestID  string `json:"request_id"`
	TurnID     string `json:"turn_id"`
	ResidentID string `json:"resident_id"`
	Model      struct {
		ProviderID string `json:"provider_id"`
		ModelID    string `json:"model_id"`
	} `json:"model"`
	Messages       []map[string]any `json:"messages"`
	Tools          []map[string]any `json:"tools"`
	Options        map[string]any   `json:"options"`
	Thinking       *bool            `json:"thinking,omitempty"`
	ResponseFormat map[string]any   `json:"response_format,omitempty"`
	DeadlineAt     string           `json:"deadline_at,omitempty"`
}

type inferenceJob struct {
	Request inferenceRequest `json:"request"`
}

type ollamaStreamChunk struct {
	Error   string `json:"error"`
	Message struct {
		Thinking  string `json:"thinking"`
		Content   string `json:"content"`
		ToolCalls []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"message"`
	Done               bool   `json:"done"`
	DoneReason         string `json:"done_reason"`
	TotalDuration      *int64 `json:"total_duration"`
	LoadDuration       *int64 `json:"load_duration"`
	PromptEvalCount    *int64 `json:"prompt_eval_count"`
	PromptEvalDuration *int64 `json:"prompt_eval_duration"`
	EvalCount          *int64 `json:"eval_count"`
	EvalDuration       *int64 `json:"eval_duration"`
}

func workerRuntimeCacheDir() (string, error) {
	if override := strings.TrimSpace(os.Getenv("HOUSE_WORKER_RUNTIME_DIR")); override != "" {
		return filepath.Clean(override), nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "house-worker", "runtime"), nil
}

func workerModelsDir() (string, error) {
	if override := strings.TrimSpace(os.Getenv("HOUSE_WORKER_MODELS_DIR")); override != "" {
		return filepath.Clean(override), nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "house-worker", "models"), nil
}

func ensureHouseRuntime(ctx context.Context, api *apiClient) (*houseRuntime, error) {
	var manifest runtimeManifest
	endpoint := "/api/v1/model-space/nodes/" + url.PathEscape(api.nodeID) + "/runtime"
	if err := api.doLong(ctx, http.MethodGet, endpoint, nil, &manifest); err != nil {
		return nil, err
	}
	if err := validateRuntimeManifest(manifest, runtime.GOOS, runtime.GOARCH); err != nil {
		return nil, err
	}

	cacheRoot, err := workerRuntimeCacheDir()
	if err != nil {
		return nil, err
	}
	rootDir := filepath.Join(cacheRoot, manifest.RuntimeID)
	if err := os.MkdirAll(rootDir, 0700); err != nil {
		return nil, fmt.Errorf("create House runtime cache: %w", err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(rootDir, 0700)
	}

	for _, file := range manifest.Files {
		if err := validateRuntimeRelativePath(file.Path); err != nil {
			return nil, err
		}
		if err := ensureRuntimeFile(ctx, api, rootDir, file); err != nil {
			return nil, err
		}
	}

	modelsDir, err := workerModelsDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(modelsDir, 0700); err != nil {
		return nil, fmt.Errorf("create worker model cache: %w", err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(modelsDir, 0700)
	}

	return &houseRuntime{
		manifest:   manifest,
		rootDir:    rootDir,
		binaryPath: filepath.Join(rootDir, filepath.FromSlash(manifest.Entrypoint)),
		modelsDir:  modelsDir,
	}, nil
}

func validateRuntimeManifest(manifest runtimeManifest, goos, goarch string) error {
	if !manifest.Success || manifest.ProtocolVersion != 2 ||
		manifest.Engine != "house-ollama" {
		return errors.New("House returned an unsupported inference runtime manifest")
	}
	if manifest.Platform != goos || manifest.Architecture != goarch {
		return fmt.Errorf(
			"House runtime targets %s/%s, but this worker is %s/%s",
			manifest.Platform, manifest.Architecture, goos, goarch,
		)
	}
	if manifest.Backend != "" {
		switch manifest.Backend {
		case "cpu", "cuda", "rocm", "vulkan", "metal":
		default:
			return fmt.Errorf("House runtime manifest contains unsupported backend %q", manifest.Backend)
		}
	}
	if manifest.RuntimeID == "" || manifest.RuntimeID == "." ||
		manifest.RuntimeID == ".." || len(manifest.RuntimeID) > 192 {
		return errors.New("House runtime manifest contains an invalid runtime ID")
	}
	for _, character := range manifest.RuntimeID {
		if !(character >= 'a' && character <= 'z') &&
			!(character >= 'A' && character <= 'Z') &&
			!(character >= '0' && character <= '9') &&
			character != '.' && character != '_' && character != '-' {
			return errors.New("House runtime manifest contains an unsafe runtime ID")
		}
	}
	if err := validateRuntimeRelativePath(manifest.Entrypoint); err != nil {
		return fmt.Errorf("House runtime manifest entrypoint: %w", err)
	}
	if len(manifest.Files) == 0 || len(manifest.Files) > 4096 {
		return errors.New("House runtime manifest has an invalid file count")
	}

	const maxRuntimeFileBytes = int64(8 * 1024 * 1024 * 1024)
	const maxRuntimeTotalBytes = int64(16 * 1024 * 1024 * 1024)
	var totalBytes int64
	seen := make(map[string]struct{}, len(manifest.Files))
	entrypointFound := false
	for _, file := range manifest.Files {
		if err := validateRuntimeRelativePath(file.Path); err != nil {
			return err
		}
		if _, exists := seen[file.Path]; exists {
			return fmt.Errorf("House runtime manifest contains duplicate file path %q", file.Path)
		}
		seen[file.Path] = struct{}{}
		if file.SizeBytes < 0 || file.SizeBytes > maxRuntimeFileBytes ||
			totalBytes > maxRuntimeTotalBytes-file.SizeBytes {
			return fmt.Errorf("House runtime manifest file sizes exceed safe limits at %q", file.Path)
		}
		totalBytes += file.SizeBytes
		if len(file.SHA256) != 64 {
			return fmt.Errorf("House runtime manifest contains an invalid SHA-256 digest for %q", file.Path)
		}
		if _, err := hex.DecodeString(file.SHA256); err != nil {
			return fmt.Errorf("House runtime manifest contains an invalid SHA-256 digest for %q", file.Path)
		}
		// Windows executables do not use the Unix executable permission bit.
		// House therefore marks Windows .exe files as non-executable in the
		// cross-platform manifest while still identifying them as the entrypoint.
		if file.Path == manifest.Entrypoint && (goos == "windows" || file.Executable) {
			entrypointFound = true
		}
	}
	if !entrypointFound {
		return errors.New("House runtime manifest does not mark its entrypoint as executable")
	}
	return nil
}

func validateRuntimeRelativePath(value string) error {
	if value == "" || filepath.IsAbs(value) ||
		strings.ContainsAny(value, "\\\\:\x00") || strings.HasPrefix(value, "/") {
		return fmt.Errorf("House runtime manifest contains an invalid path %q", value)
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("House runtime manifest contains an unsafe path %q", value)
		}
	}
	return nil
}

func ensureRuntimeFile(ctx context.Context, api *apiClient, rootDir string, file runtimeFile) error {
	if err := validateRuntimeRelativePath(file.Path); err != nil {
		return err
	}
	path := filepath.Join(rootDir, filepath.FromSlash(file.Path))
	if info, err := os.Stat(path); err == nil {
		if info.IsDir() {
			return fmt.Errorf("House runtime path is a directory where a file is required: %s", file.Path)
		}
		if info.Size() == file.SizeBytes {
			digest, digestErr := hashFile(path)
			if digestErr == nil && strings.EqualFold(digest, file.SHA256) {
				if file.Executable && runtime.GOOS != "windows" {
					_ = os.Chmod(path, 0755)
				}
				return nil
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create runtime directory for %s: %w", file.Path, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".house-runtime-*")
	if err != nil {
		return fmt.Errorf("create temporary runtime file %s: %w", file.Path, err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if runtime.GOOS != "windows" {
		_ = tmp.Chmod(0600)
	}

	endpoint := api.base + "/api/v1/model-space/nodes/" +
		url.PathEscape(api.nodeID) + "/runtime/file?path=" + url.QueryEscape(file.Path)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		_ = tmp.Close()
		return err
	}
	request.Header.Set("Accept", "application/octet-stream")
	request.Header.Set("Authorization", "Bearer "+api.token)

	client := &http.Client{
		Timeout:   0,
		Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(request)
	if err != nil {
		_ = tmp.Close()
		return fmt.Errorf("download House runtime file %s: %w", file.Path, err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		_ = tmp.Close()
		return &httpStatusError{
			StatusCode: response.StatusCode,
			Body:       strings.TrimSpace(string(data)),
		}
	}

	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(tmp, hash), response.Body)
	closeErr := tmp.Close()
	if copyErr != nil {
		return fmt.Errorf("download House runtime file %s: %w", file.Path, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close downloaded House runtime file %s: %w", file.Path, closeErr)
	}
	if written != file.SizeBytes {
		return fmt.Errorf("runtime file %s size mismatch: got %d, want %d",
			file.Path, written, file.SizeBytes)
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if !strings.EqualFold(actual, file.SHA256) {
		return fmt.Errorf("runtime file %s failed SHA-256 verification", file.Path)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("install House runtime file %s: %w", file.Path, err)
	}
	if file.Executable && runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0755); err != nil {
			return fmt.Errorf("make House runtime executable %s: %w", file.Path, err)
		}
	}
	return nil
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func reserveWorkerPort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok || addr.Port < 1 || addr.Port > 65535 {
		return 0, errors.New("operating system did not assign a valid worker runtime port")
	}
	return addr.Port, nil
}

func setEnv(env []string, key, value string) []string {
	result := make([]string, 0, len(env)+1)
	prefix := key + "="
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			result = append(result, item)
		}
	}
	return append(result, prefix+value)
}

func runtimeLibraryDirectories(rootDir string) []string {
	roots := []string{
		filepath.Join(rootDir, "build", "lib", "ollama"),
		filepath.Join(rootDir, "lib", "ollama"),
	}
	directories := make([]string, 0, 8)
	seen := make(map[string]struct{})
	add := func(path string) {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return
		}
		if _, exists := seen[path]; exists {
			return
		}
		seen[path] = struct{}{}
		directories = append(directories, path)
	}
	for _, root := range roots {
		add(root)
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				add(filepath.Join(root, entry.Name()))
			}
		}
	}
	return directories
}

func appendRuntimePath(env []string, key string, directories []string) []string {
	previous := ""
	prefix := key + "="
	for _, item := range env {
		if strings.HasPrefix(item, prefix) {
			previous = strings.TrimPrefix(item, prefix)
			break
		}
	}
	parts := make([]string, 0, len(directories)+4)
	for _, directory := range directories {
		if directory != "" {
			parts = append(parts, directory)
		}
	}
	if previous != "" {
		parts = append(parts, strings.Split(previous, string(os.PathListSeparator))...)
	}
	return setEnv(env, key, strings.Join(parts, string(os.PathListSeparator)))
}

func (rt *houseRuntime) start(ctx context.Context) error {
	rt.mu.Lock()
	if rt.cmd != nil {
		rt.mu.Unlock()
		return nil
	}
	rt.mu.Unlock()

	port, err := reserveWorkerPort()
	if err != nil {
		return err
	}
	rt.baseURL = "http://127.0.0.1:" + strconv.Itoa(port)

	cmdCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(cmdCtx, rt.binaryPath, "serve")
	cmd.Dir = rt.rootDir
	env := os.Environ()
	env = setEnv(env, "OLLAMA_HOST", "127.0.0.1:"+strconv.Itoa(port))
	env = setEnv(env, "OLLAMA_MODELS", rt.modelsDir)
	if rt.manifest.Environment.NumParallel != "" {
		env = setEnv(env, "OLLAMA_NUM_PARALLEL", rt.manifest.Environment.NumParallel)
	}
	if rt.manifest.Environment.ContextLength != "" {
		env = setEnv(env, "OLLAMA_CONTEXT_LENGTH", rt.manifest.Environment.ContextLength)
	}
	if rt.manifest.Environment.FlashAttention != "" {
		env = setEnv(env, "OLLAMA_FLASH_ATTENTION", rt.manifest.Environment.FlashAttention)
	}
	if rt.manifest.Environment.KVCacheType != "" {
		env = setEnv(env, "OLLAMA_KV_CACHE_TYPE", rt.manifest.Environment.KVCacheType)
	}

	libraryDirs := runtimeLibraryDirectories(rt.rootDir)
	switch runtime.GOOS {
	case "windows":
		env = appendRuntimePath(env, "PATH", libraryDirs)
	case "darwin":
		env = appendRuntimePath(env, "DYLD_LIBRARY_PATH", libraryDirs)
	default:
		env = appendRuntimePath(env, "LD_LIBRARY_PATH", libraryDirs)
	}
	cmd.Env = env
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return fmt.Errorf("start House inference runtime: %w", err)
	}

	done := make(chan struct{})
	go func() {
		err := cmd.Wait()
		rt.mu.Lock()
		rt.exitErr = err
		close(done)
		rt.mu.Unlock()
	}()

	rt.mu.Lock()
	rt.cmd = cmd
	rt.cancel = cancel
	rt.done = done
	rt.exitErr = nil
	rt.mu.Unlock()

	if err := rt.waitReady(ctx); err != nil {
		_ = rt.stop()
		return err
	}
	return nil
}

func (rt *houseRuntime) waitReady(ctx context.Context) error {
	client := &http.Client{
		Timeout:   1500 * time.Millisecond,
		Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-rt.done:
			rt.mu.Lock()
			err := rt.exitErr
			rt.mu.Unlock()
			if err == nil {
				return errors.New("House inference runtime exited before becoming healthy")
			}
			return fmt.Errorf("House inference runtime exited before becoming healthy: %w", err)
		default:
		}

		request, err := http.NewRequestWithContext(ctx, http.MethodGet, rt.baseURL+"/api/version", nil)
		if err == nil {
			response, requestErr := client.Do(request)
			if requestErr == nil {
				var payload struct {
					Version string `json:"version"`
				}
				decodeErr := json.NewDecoder(io.LimitReader(response.Body, 64*1024)).Decode(&payload)
				_ = response.Body.Close()
				// Version is diagnostic metadata, not a readiness requirement. A valid
				// API response proves the local server is responding even when the
				// build did not embed a version string.
				if response.StatusCode >= 200 && response.StatusCode < 300 && decodeErr == nil {
					rt.version = payload.Version
					return nil
				}
			}
		}

		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
	return errors.New("House inference runtime did not become healthy within 45 seconds")
}

func (rt *houseRuntime) stop() error {
	rt.mu.Lock()
	cmd := rt.cmd
	cancel := rt.cancel
	done := rt.done
	rt.cmd = nil
	rt.cancel = nil
	rt.done = nil
	rt.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if cmd == nil {
		return nil
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if done != nil {
		select {
		case <-done:
			return nil
		case <-time.After(5 * time.Second):
			return errors.New("House inference runtime did not stop within 5 seconds")
		}
	}
	return nil
}

func (rt *houseRuntime) inspectModelCapabilities(
	ctx context.Context,
	client *http.Client,
	modelID string,
) ([]string, string) {
	now := time.Now()
	rt.mu.Lock()
	if cached, ok := rt.modelCapabilitiesCache[modelID]; ok {
		ttl := 5 * time.Minute
		if cached.inspectionError != "" {
			ttl = 30 * time.Second
		}
		if now.Sub(cached.checkedAt) < ttl {
			capabilities := append([]string(nil), cached.capabilities...)
			rt.mu.Unlock()
			return capabilities, cached.inspectionError
		}
	}
	rt.mu.Unlock()

	body, err := json.Marshal(map[string]any{"model": modelID, "verbose": false})
	if err != nil {
		return []string{}, err.Error()
	}
	inspectionCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	request, err := http.NewRequestWithContext(inspectionCtx, http.MethodPost, rt.baseURL+"/api/show", bytes.NewReader(body))
	if err != nil {
		return []string{}, err.Error()
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return rt.cacheModelCapabilities(modelID, nil, err.Error())
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return rt.cacheModelCapabilities(
			modelID, nil, fmt.Sprintf("Ollama model inspection returned HTTP %d", response.StatusCode),
		)
	}
	var metadata struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&metadata); err != nil {
		return rt.cacheModelCapabilities(modelID, nil, err.Error())
	}
	allowed := map[string]struct{}{
		"completion": {}, "tools": {}, "vision": {}, "embedding": {},
	}
	capabilities := make([]string, 0, len(metadata.Capabilities))
	seen := make(map[string]struct{})
	for _, capability := range metadata.Capabilities {
		if _, ok := allowed[capability]; !ok {
			continue
		}
		if _, duplicate := seen[capability]; duplicate {
			continue
		}
		seen[capability] = struct{}{}
		capabilities = append(capabilities, capability)
	}
	return rt.cacheModelCapabilities(modelID, capabilities, "")
}

func (rt *houseRuntime) cacheModelCapabilities(modelID string, capabilities []string, inspectionError string) ([]string, string) {
	if len(inspectionError) > 160 {
		inspectionError = inspectionError[:160]
	}
	copyOfCapabilities := append([]string(nil), capabilities...)
	rt.mu.Lock()
	if rt.modelCapabilitiesCache == nil {
		rt.modelCapabilitiesCache = make(map[string]modelCapabilitiesCacheEntry)
	}
	rt.modelCapabilitiesCache[modelID] = modelCapabilitiesCacheEntry{
		checkedAt:       time.Now(),
		capabilities:    copyOfCapabilities,
		inspectionError: inspectionError,
	}
	rt.mu.Unlock()
	return append([]string(nil), copyOfCapabilities...), inspectionError
}

func (rt *houseRuntime) info(ctx context.Context) (houseRuntimeInfo, error) {
	info := houseRuntimeInfo{
		Status:          "available",
		Engine:          "house-ollama",
		Version:         rt.version,
		InstalledModels: []houseModel{},
		LoadedModels:    []houseLoadedModel{},
	}
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}

	var tags struct {
		Models []struct {
			Name string `json:"name"`
			Size uint64 `json:"size"`
		} `json:"models"`
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rt.baseURL+"/api/tags", nil)
	if err != nil {
		return info, err
	}
	response, err := client.Do(request)
	if err != nil {
		return info, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_ = response.Body.Close()
		return info, fmt.Errorf("House runtime model inventory returned HTTP %d", response.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&tags); err != nil {
		_ = response.Body.Close()
		return info, err
	}
	_ = response.Body.Close()

	var ps struct {
		Models []struct {
			Name    string `json:"name"`
			Model   string `json:"model"`
			VRAM    uint64 `json:"size_vram"`
			Context uint64 `json:"context_length"`
		} `json:"models"`
	}
	request, err = http.NewRequestWithContext(ctx, http.MethodGet, rt.baseURL+"/api/ps", nil)
	if err == nil {
		if response, requestErr := client.Do(request); requestErr == nil {
			if response.StatusCode >= 200 && response.StatusCode < 300 {
				_ = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&ps)
			}
			_ = response.Body.Close()
		}
	}

	loaded := map[string]houseLoadedModel{}
	for _, model := range ps.Models {
		name := model.Name
		if name == "" {
			name = model.Model
		}
		if name != "" {
			loaded[name] = houseLoadedModel{
				Name: name, VRAMBytes: model.VRAM, ContextLength: model.Context,
			}
		}
	}
	installed := tags.Models
	if len(installed) > 64 {
		installed = installed[:64]
	}
	info.InstalledModels = make([]houseModel, len(installed))
	for offset := 0; offset < len(installed); offset += 4 {
		end := offset + 4
		if end > len(installed) {
			end = len(installed)
		}
		var wait sync.WaitGroup
		for index := offset; index < end; index++ {
			index := index
			model := installed[index]
			wait.Add(1)
			go func() {
				defer wait.Done()
				capabilities, inspectionError := rt.inspectModelCapabilities(ctx, client, model.Name)
				info.InstalledModels[index] = houseModel{
					Name:            model.Name,
					SizeBytes:       model.Size,
					Loaded:          loaded[model.Name].Name != "",
					Capabilities:    capabilities,
					InspectionError: inspectionError,
				}
			}()
		}
		wait.Wait()
	}
	for _, model := range loaded {
		info.LoadedModels = append(info.LoadedModels, model)
	}
	return info, nil
}

func buildOllamaChatPayload(request inferenceRequest) ([]byte, error) {
	messages := make([]map[string]any, 0, len(request.Messages))
	for _, message := range request.Messages {
		converted := map[string]any{
			"role":    message["role"],
			"content": message["content"],
		}
		if images, ok := message["images"].([]any); ok {
			convertedImages := make([]string, 0, len(images))
			for _, image := range images {
				value, ok := image.(string)
				if !ok {
					continue
				}
				if comma := strings.Index(value, ","); comma >= 0 {
					value = value[comma+1:]
				}
				convertedImages = append(convertedImages, value)
			}
			if len(convertedImages) > 0 {
				converted["images"] = convertedImages
			}
		}
		if toolCalls, ok := message["tool_calls"].([]any); ok {
			convertedCalls := make([]map[string]any, 0, len(toolCalls))
			for _, raw := range toolCalls {
				call, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				function := map[string]any{
					"name":      call["name"],
					"arguments": call["arguments"],
				}
				convertedCalls = append(convertedCalls, map[string]any{"function": function})
			}
			if len(convertedCalls) > 0 {
				converted["tool_calls"] = convertedCalls
			}
		}
		if name, ok := message["name"].(string); ok {
			converted["tool_name"] = name
		}
		messages = append(messages, converted)
	}

	body := map[string]any{
		"model":    request.Model.ModelID,
		"messages": messages,
		"stream":   true,
	}
	if len(request.Tools) > 0 {
		body["tools"] = request.Tools
	}
	if request.ResponseFormat != nil {
		body["format"] = request.ResponseFormat
	}
	if request.Thinking != nil {
		body["think"] = *request.Thinking
	}
	options := map[string]any{}
	for key, value := range request.Options {
		switch key {
		case "max_output_tokens":
			options["num_predict"] = value
		case "keep_alive":
			body["keep_alive"] = value
		case "temperature", "top_p", "stop":
			options[key] = value
		}
	}
	if len(options) > 0 {
		body["options"] = options
	}
	return json.Marshal(body)
}

func (rt *houseRuntime) infer(ctx context.Context, request inferenceRequest, emit func(string, map[string]any) error) error {
	encoded, err := buildOllamaChatPayload(request)
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout:   0,
		Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, rt.baseURL+"/api/chat", bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Accept", "application/x-ndjson")
	started := time.Now()
	response, err := client.Do(httpRequest)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, 16*1024))
		return fmt.Errorf(
			"House runtime inference returned HTTP %d: %s",
			response.StatusCode, strings.TrimSpace(string(data)),
		)
	}

	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	firstContent := time.Time{}
	sawThinking := false
	toolCallIndex := 0
	for scanner.Scan() {
		var chunk ollamaStreamChunk
		if err := json.Unmarshal(scanner.Bytes(), &chunk); err != nil {
			return fmt.Errorf("decode House runtime inference event: %w", err)
		}
		if chunk.Error != "" {
			return errors.New(chunk.Error)
		}
		if chunk.Message.Thinking != "" && !sawThinking {
			sawThinking = true
			if err := emit("activity", map[string]any{"kind": "thinking"}); err != nil {
				return err
			}
		}
		if chunk.Message.Content != "" {
			if firstContent.IsZero() {
				firstContent = time.Now()
			}
			if err := emit("content.delta", map[string]any{"text": chunk.Message.Content}); err != nil {
				return err
			}
		}
		for _, call := range chunk.Message.ToolCalls {
			name := strings.TrimSpace(call.Function.Name)
			if name == "" {
				return errors.New("House runtime returned a tool call without a function name")
			}
			args := map[string]any{}
			rawArguments := bytes.TrimSpace(call.Function.Arguments)
			if len(rawArguments) > 0 && string(rawArguments) != "null" {
				if err := json.Unmarshal(rawArguments, &args); err != nil {
					return fmt.Errorf("decode tool arguments for %s: %w", name, err)
				}
				if args == nil {
					args = map[string]any{}
				}
			}
			callID := call.ID
			if callID == "" {
				callID = fmt.Sprintf("worker-%s-%d", request.RequestID, toolCallIndex)
			}
			toolCallIndex++
			if err := emit("tool.call", map[string]any{
				"id":        callID,
				"name":      name,
				"arguments": args,
			}); err != nil {
				return err
			}
		}
		if chunk.Done {
			usage := map[string]any{}
			if chunk.PromptEvalCount != nil {
				usage["input_tokens"] = *chunk.PromptEvalCount
			}
			if chunk.EvalCount != nil {
				usage["output_tokens"] = *chunk.EvalCount
			}
			if chunk.PromptEvalCount != nil && chunk.EvalCount != nil {
				usage["total_tokens"] = *chunk.PromptEvalCount + *chunk.EvalCount
			}
			if chunk.TotalDuration != nil {
				usage["duration_ms"] = float64(*chunk.TotalDuration) / 1_000_000.0
			}
			if !firstContent.IsZero() {
				usage["time_to_first_content_ms"] =
					float64(firstContent.Sub(started).Microseconds()) / 1000.0
			}
			if len(usage) > 0 {
				if err := emit("usage", usage); err != nil {
					return err
				}
			}
			finishReason := chunk.DoneReason
			if finishReason == "" {
				finishReason = "stop"
			}
			return emit("completed", map[string]any{"finish_reason": finishReason})
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return errors.New("House runtime inference stream ended without a terminal event")
}
