package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

const (
	maxModelTransferManifestBytes = 512 * 1024
	maxModelTransferBlobBytes     = int64(256 * 1024 * 1024 * 1024)
	maxModelTransferTotalBytes    = int64(512 * 1024 * 1024 * 1024)
	maxModelTransferBlobs         = 512
)

var (
	modelTransferDigestPattern = regexp.MustCompile(`^sha256:([0-9a-f]{64})package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

const (
	maxModelTransferManifestBytes = 512 * 1024
	maxModelTransferBlobBytes     = int64(256 * 1024 * 1024 * 1024)
	maxModelTransferTotalBytes    = int64(512 * 1024 * 1024 * 1024)
	maxModelTransferBlobs         = 512
)

)
	modelTransferIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-8][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

const (
	maxModelTransferManifestBytes = 512 * 1024
	maxModelTransferBlobBytes     = int64(256 * 1024 * 1024 * 1024)
	maxModelTransferTotalBytes    = int64(512 * 1024 * 1024 * 1024)
	maxModelTransferBlobs         = 512
)

)
)

type modelTransferBlob struct {
	Digest    string `json:"digest"`
	SizeBytes int64  `json:"size_bytes"`
}

type modelTransferPlan struct {
	Success               bool                `json:"success"`
	Model                 string              `json:"model"`
	TransferID            string              `json:"transfer_id"`
	ManifestPath          string              `json:"manifest_path"`
	ManifestSHA256        string              `json:"manifest_sha256"`
	ManifestSizeBytes     int64               `json:"manifest_size_bytes"`
	ManifestContentBase64 string              `json:"manifest_content_base64"`
	Blobs                 []modelTransferBlob `json:"blobs"`
	TotalBytes            int64               `json:"total_bytes"`
}

type modelTransferProgress struct {
	Model           string
	CompletedBytes  int64
	TotalBytes      int64
	CurrentBlob     string
	CurrentBlobSize int64
}

type houseModelSummary struct {
	Name         string   `json:"name"`
	SizeBytes    uint64   `json:"size_bytes"`
	Digest       string   `json:"digest"`
	Capabilities []string `json:"capabilities"`
}

func validModelTransferName(model string) bool {
	if len(model) < 1 || len(model) > 255 ||
		!regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,254}$`).MatchString(model) {
		return false
	}
	for _, part := range strings.Split(model, "/") {
		if part == "" || part == "." || part == ".." || strings.Contains(part, "..") {
			return false
		}
	}
	return true
}

func listHouseModels(ctx context.Context, api *apiClient) ([]houseModelSummary, error) {
	var response struct {
		Success bool                `json:"success"`
		Models  []houseModelSummary `json:"models"`
	}
	path := "/api/v1/model-space/nodes/" + url.PathEscape(api.nodeID) + "/models/transfer/catalog"
	if err := api.doLong(ctx, http.MethodGet, path, nil, &response); err != nil {
		return nil, err
	}
	if !response.Success {
		return nil, errors.New("House returned an invalid model catalog")
	}
	return response.Models, nil
}

func installHouseModel(ctx context.Context, api *apiClient, modelName string, output io.Writer) error {
	modelName = strings.TrimSpace(modelName)
	if !validModelTransferName(modelName) {
		return errors.New("enter an exact House-installed model name, such as qwen3:4b")
	}
	if output == nil {
		output = io.Discard
	}

	modelsDir, err := workerModelsDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(modelsDir, 0700); err != nil {
		return fmt.Errorf("create worker model cache: %w", err)
	}
	if runtimeIsUnix() {
		if err := os.Chmod(modelsDir, 0700); err != nil {
			return fmt.Errorf("restrict worker model cache permissions: %w", err)
		}
	}

	manifestURL := "/api/v1/model-space/nodes/" + url.PathEscape(api.nodeID) +
		"/models/transfer/manifest?model=" + url.QueryEscape(modelName)
	var plan modelTransferPlan
	if err := api.doLong(ctx, http.MethodGet, manifestURL, nil, &plan); err != nil {
		return fmt.Errorf("request House model transfer plan: %w", err)
	}
	manifestBytes, err := validateModelTransferPlan(plan, modelName)
	if err != nil {
		return err
	}

	if err := checkExistingModelManifest(modelsDir, plan.ManifestPath, plan.ManifestSHA256, modelName); err != nil {
		return err
	}

	fmt.Fprintf(output, "Preparing %s · %s across %d content-addressed blob(s).\n",
		modelName, formatTransferBytes(plan.TotalBytes), len(plan.Blobs))

	var completed int64
	for _, blob := range plan.Blobs {
		finalPath, pathErr := safeWorkerStorePath(modelsDir, filepath.Join("blobs", "sha256-"+strings.TrimPrefix(blob.Digest, "sha256:")), true)
		if pathErr != nil {
			return fmt.Errorf("prepare worker model blob path: %w", pathErr)
		}
		alreadyPresent, verifyErr := verifyModelBlob(finalPath, blob)
		if verifyErr != nil {
			return verifyErr
		}
		if alreadyPresent {
			completed += blob.SizeBytes
			continue
		}
		fmt.Fprintf(output, "Transferring %s · %s\n", blob.Digest, formatTransferBytes(blob.SizeBytes))
		if err := downloadModelBlob(ctx, api, modelsDir, plan.TransferID, blob, func(written int64) {
			current := completed + written
			fmt.Fprintf(output, "\r  %s / %s", formatTransferBytes(current), formatTransferBytes(plan.TotalBytes))
		}); err != nil {
			fmt.Fprintln(output)
			return fmt.Errorf("transfer %s was interrupted; rerun the same install command to resume: %w", blob.Digest, err)
		}
		completed += blob.SizeBytes
		fmt.Fprintf(output, "\r  %s / %s\n", formatTransferBytes(completed), formatTransferBytes(plan.TotalBytes))
	}

	if err := installModelManifest(modelsDir, plan.ManifestPath, manifestBytes, plan.ManifestSHA256); err != nil {
		return err
	}
	fmt.Fprintf(output, "Installed %s in the worker's House-managed model store.\n", modelName)
	return nil
}

func validateModelTransferPlan(plan modelTransferPlan, requestedModel string) ([]byte, error) {
	if !plan.Success || plan.Model != requestedModel || !modelTransferIDPattern.MatchString(plan.TransferID) {
		return nil, errors.New("House returned an invalid model transfer plan")
	}
	if !safeWorkerManifestPath(plan.ManifestPath) {
		return nil, errors.New("House returned an unsafe model manifest path")
	}
	if plan.ManifestSizeBytes < 1 || plan.ManifestSizeBytes > maxModelTransferManifestBytes ||
		len(plan.ManifestSHA256) != 64 {
		return nil, errors.New("House returned an invalid model manifest size or digest")
	}
	manifestBytes, err := base64.StdEncoding.DecodeString(plan.ManifestContentBase64)
	if err != nil || int64(len(manifestBytes)) != plan.ManifestSizeBytes {
		return nil, errors.New("House model manifest content failed size validation")
	}
	sum := sha256.Sum256(manifestBytes)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), plan.ManifestSHA256) {
		return nil, errors.New("House model manifest failed SHA-256 verification")
	}
	var parsed map[string]any
	if err := json.Unmarshal(manifestBytes, &parsed); err != nil || parsed == nil {
		return nil, errors.New("House model manifest is not valid JSON")
	}
	if len(plan.Blobs) == 0 || len(plan.Blobs) > maxModelTransferBlobs {
		return nil, errors.New("House returned an invalid model blob list")
	}
	seen := make(map[string]struct{}, len(plan.Blobs))
	var total int64
	for _, blob := range plan.Blobs {
		match := modelTransferDigestPattern.FindStringSubmatch(strings.ToLower(blob.Digest))
		if match == nil || blob.SizeBytes < 1 || blob.SizeBytes > maxModelTransferBlobBytes ||
			total > maxModelTransferTotalBytes-blob.SizeBytes {
			return nil, errors.New("House returned an invalid model blob descriptor")
		}
		if _, duplicate := seen[match[1]]; duplicate {
			return nil, errors.New("House returned a duplicate model blob")
		}
		seen[match[1]] = struct{}{}
		total += blob.SizeBytes
	}
	if total != plan.TotalBytes || total > maxModelTransferTotalBytes {
		return nil, errors.New("House model transfer byte total does not match its blob list")
	}
	return manifestBytes, nil
}

func safeWorkerManifestPath(path string) bool {
	if err := validateRuntimeRelativePath(path); err != nil {
		return false
	}
	return strings.HasPrefix(path, "manifests/") || strings.HasPrefix(path, "manifests-v2/")
}

func verifyModelBlob(path string, blob modelTransferBlob) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect existing model blob: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("worker model blob path is not a regular file: %s", filepath.Base(path))
	}
	if info.Size() != blob.SizeBytes {
		if err := os.Remove(path); err != nil {
			return false, fmt.Errorf("remove incomplete worker model blob: %w", err)
		}
		return false, nil
	}
	digest, err := hashFile(path)
	if err != nil {
		return false, fmt.Errorf("verify existing worker model blob: %w", err)
	}
	want := strings.TrimPrefix(strings.ToLower(blob.Digest), "sha256:")
	if digest != want {
		if err := os.Remove(path); err != nil {
			return false, fmt.Errorf("remove corrupt worker model blob: %w", err)
		}
		return false, nil
	}
	return true, nil
}

func downloadModelBlob(
	ctx context.Context,
	api *apiClient,
	modelsDir string,
	transferID string,
	blob modelTransferBlob,
	onProgress func(int64),
) error {
	hexDigest := strings.TrimPrefix(strings.ToLower(blob.Digest), "sha256:")
	relativeBlobPath := filepath.Join("blobs", "sha256-"+hexDigest)
	finalPath, err := safeWorkerStorePath(modelsDir, relativeBlobPath, true)
	if err != nil {
		return fmt.Errorf("prepare worker blob directory: %w", err)
	}
	partPath := finalPath + ".partial"

	if present, err := verifyModelBlob(finalPath, blob); err != nil {
		return err
	} else if present {
		return nil
	}

	offset := int64(0)
	if info, err := os.Lstat(partPath); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("worker partial model blob is not a regular file")
		}
		if info.Size() > blob.SizeBytes {
			if err := os.Remove(partPath); err != nil {
				return fmt.Errorf("discard oversized partial model blob: %w", err)
			}
		} else {
			offset = info.Size()
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect partial model blob: %w", err)
	}

	if offset == blob.SizeBytes {
		digest, err := hashFile(partPath)
		if err != nil {
			return err
		}
		if digest != hexDigest {
			if err := os.Remove(partPath); err != nil {
				return err
			}
			offset = 0
		} else {
			if err := os.Rename(partPath, finalPath); err != nil {
				return fmt.Errorf("install verified model blob: %w", err)
			}
			return nil
		}
	}

	blobURL := "/api/v1/model-space/nodes/" + url.PathEscape(api.nodeID) +
		"/models/transfer/blob?digest=" + url.QueryEscape(blob.Digest) + "&transfer_id=" + url.QueryEscape(transferID)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, api.base+blobURL, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/octet-stream")
	request.Header.Set("Authorization", "Bearer "+api.token)
	if offset > 0 {
		request.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
	}
	response, err := api.longHTTP.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	if offset > 0 {
		if response.StatusCode != http.StatusPartialContent {
			return fmt.Errorf("House did not honor the resume range (HTTP %d)", response.StatusCode)
		}
		expectedRange := fmt.Sprintf("bytes %d-%d/%d", offset, blob.SizeBytes-1, blob.SizeBytes)
		if response.Header.Get("Content-Range") != expectedRange {
			return errors.New("House returned a mismatched model blob range")
		}
	} else if response.StatusCode != http.StatusOK {
		return transferHTTPError(response)
	}

	expectedRemaining := blob.SizeBytes - offset
	if response.ContentLength >= 0 && response.ContentLength != expectedRemaining {
		return fmt.Errorf("House model blob response length mismatch: got %d, expected %d",
			response.ContentLength, expectedRemaining)
	}

	flags := os.O_CREATE | os.O_WRONLY
	if offset > 0 {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	file, err := os.OpenFile(partPath, flags, 0600)
	if err != nil {
		return fmt.Errorf("open partial model blob: %w", err)
	}
	if runtimeIsUnix() {
		_ = file.Chmod(0600)
	}
	written := int64(0)
	buffer := make([]byte, 2*1024*1024)
	for {
		n, readErr := response.Body.Read(buffer)
		if n > 0 {
			written += int64(n)
			if written > expectedRemaining {
				_ = file.Close()
				return errors.New("House sent more model blob data than declared")
			}
			writtenToFile, writeErr := file.Write(buffer[:n])
			if writeErr != nil {
				_ = file.Sync()
				_ = file.Close()
				return fmt.Errorf("write partial model blob: %w", writeErr)
			}
			if writtenToFile != n {
				_ = file.Sync()
				_ = file.Close()
				return io.ErrShortWrite
			}
			onProgress(written)
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				_ = file.Sync()
				_ = file.Close()
				return readErr
			}
			break
		}
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("flush partial model blob: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close partial model blob: %w", err)
	}
	if written != expectedRemaining {
		return fmt.Errorf("model blob transfer was incomplete: received %d of %d bytes", written, expectedRemaining)
	}

	digest, err := hashFile(partPath)
	if err != nil {
		return fmt.Errorf("verify downloaded model blob: %w", err)
	}
	if digest != hexDigest {
		_ = os.Remove(partPath)
		return errors.New("downloaded model blob failed SHA-256 verification")
	}
	if err := os.Rename(partPath, finalPath); err != nil {
		return fmt.Errorf("install verified model blob: %w", err)
	}
	return nil
}

func transferHTTPError(response *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	return fmt.Errorf("House model transfer returned HTTP %d: %s",
		response.StatusCode, strings.TrimSpace(string(data)))
}

func safeWorkerStorePath(modelsDir, relativePath string, createParents bool) (string, error) {
	if err := validateRuntimeRelativePath(filepath.ToSlash(relativePath)); err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(modelsDir)
	if err != nil {
		return "", fmt.Errorf("resolve worker model store: %w", err)
	}
	candidate := filepath.Join(root, filepath.FromSlash(relativePath))
	parent := filepath.Dir(candidate)
	if createParents {
		if err := os.MkdirAll(parent, 0700); err != nil {
			return "", err
		}
	}
	realParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, realParent)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", errors.New("worker model store path escapes its root")
	}
	return filepath.Join(realParent, filepath.Base(candidate)), nil
}

func checkExistingModelManifest(modelsDir, relativePath, digest, modelName string) error {
	path, err := safeWorkerStorePath(modelsDir, relativePath, true)
	if err != nil {
		return fmt.Errorf("prepare worker model manifest path: %w", err)
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect existing worker model manifest: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("existing worker model manifest path is not a regular file")
	}
	existing, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read existing worker model manifest: %w", err)
	}
	sum := sha256.Sum256(existing)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), digest) {
		return fmt.Errorf("worker already has a different manifest for %s; refusing to overwrite it", modelName)
	}
	return nil
}

func installModelManifest(modelsDir, relativePath string, content []byte, digest string) error {
	if !safeWorkerManifestPath(relativePath) {
		return errors.New("refusing to install an unsafe House model manifest path")
	}
	sum := sha256.Sum256(content)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), digest) {
		return errors.New("refusing to install a model manifest with a mismatched digest")
	}
	finalPath, err := safeWorkerStorePath(modelsDir, relativePath, true)
	if err != nil {
		return fmt.Errorf("prepare worker model manifest directory: %w", err)
	}
	if err := checkExistingModelManifest(modelsDir, relativePath, digest, "selected model"); err != nil {
		return err
	}

	directory := filepath.Dir(finalPath)
	temporary, err := os.CreateTemp(directory, ".house-model-manifest-*")
	if err != nil {
		return fmt.Errorf("create temporary model manifest: %w", err)
	}
	tempPath := temporary.Name()
	defer os.Remove(tempPath)
	if runtimeIsUnix() {
		_ = temporary.Chmod(0600)
	}
	if _, err := temporary.Write(content); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("write model manifest: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("flush model manifest: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close model manifest: %w", err)
	}
	if err := os.Rename(tempPath, finalPath); err != nil {
		return fmt.Errorf("install worker model manifest: %w", err)
	}
	return nil
}

func formatTransferBytes(value int64) string {
	const unit = 1024
	if value < unit {
		return strconv.FormatInt(value, 10) + " B"
	}
	div, exp := int64(unit), 0
	for n := value / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(value)/float64(div), "KMGTPE"[exp])
}

func runtimeIsUnix() bool {
	return runtime.GOOS != "windows"
}

func pairedWorkerAPI() (*apiClient, error) {
	path, err := configPath()
	if err != nil {
		return nil, err
	}
	cfg, err := loadConfig(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("not paired with a House server; run 'house-worker pair' first")
		}
		return nil, fmt.Errorf("load worker configuration: %w", err)
	}
	api := newAPIClient(cfg.HouseURL, cfg.NodeToken)
	api.nodeID = cfg.NodeID
	return api, nil
}
