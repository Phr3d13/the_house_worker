package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func transferFixture(t *testing.T, name string, blob []byte) (modelTransferPlan, modelTransferBlob, []byte) {
	t.Helper()
	blobHash := sha256.Sum256(blob)
	blobDigest := "sha256:" + hex.EncodeToString(blobHash[:])
	manifest := []byte(fmt.Sprintf(
		`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","config":{"digest":%q,"size":%d},"layers":[]}`,
		blobDigest, len(blob),
	))
	manifestHash := sha256.Sum256(manifest)
	plan := modelTransferPlan{
		Success:               true,
		Model:                 name,
		TransferID:            "123e4567-e89b-42d3-a456-426614174000",
		ManifestPath:          "manifests-v2/ollama.com/library/qwen3/4b",
		ManifestSHA256:        hex.EncodeToString(manifestHash[:]),
		ManifestSizeBytes:     int64(len(manifest)),
		ManifestContentBase64: base64.StdEncoding.EncodeToString(manifest),
		Blobs:                 []modelTransferBlob{{Digest: blobDigest, SizeBytes: int64(len(blob))}},
		TotalBytes:            int64(len(blob)),
	}
	return plan, plan.Blobs[0], manifest
}

func transferTestAPI(t *testing.T, handler http.Handler) *apiClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	api := newAPIClient(server.URL, "01234567890123456789012345678901")
	api.nodeID = "node-test"
	return api
}

func TestInstallHouseModelResumesInterruptedBlobTransfer(t *testing.T) {
	modelName := "qwen3:4b"
	blobBytes := []byte("content-addressed model layer data that can resume")
	plan, blob, manifest := transferFixture(t, modelName, blobBytes)
	modelsDir := t.TempDir()
	t.Setenv("HOUSE_WORKER_MODELS_DIR", modelsDir)

	var mu sync.Mutex
	initialRequests := 0
	resumeOffsets := []int64{}
	api := transferTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer 01234567890123456789012345678901" {
			t.Errorf("authorization = %q", got)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/manifest"):
			_ = json.NewEncoder(w).Encode(plan)
		case strings.HasSuffix(r.URL.Path, "/blob"):
			if got := r.URL.Query().Get("digest"); got != blob.Digest {
				t.Errorf("blob digest = %q, want %q", got, blob.Digest)
			}
			if got := r.URL.Query().Get("transfer_id"); got != plan.TransferID {
				t.Errorf("transfer ID = %q, want %q", got, plan.TransferID)
			}
			rangeHeader := r.Header.Get("Range")
			if rangeHeader == "" {
				mu.Lock()
				initialRequests++
				count := initialRequests
				mu.Unlock()
				if count == 1 {
					cut := 9
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(blobBytes[:cut])
					// Flush the truncated response before aborting. The manifest
					// request leaves this connection reusable, so net/http may
					// transparently retry the GET if the abort happens before any
					// response bytes reach the client.
					flusher, ok := w.(http.Flusher)
					if !ok {
						t.Error("test server response writer does not support flushing")
					} else {
						flusher.Flush()
					}
					panic(http.ErrAbortHandler)
				}
				_, _ = w.Write(blobBytes)
				return
			}
			rangeValue := strings.TrimPrefix(rangeHeader, "bytes=")
			if !strings.HasSuffix(rangeValue, "-") {
				t.Errorf("invalid resume range %q", rangeHeader)
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			offset, err := strconv.ParseInt(strings.TrimSuffix(rangeValue, "-"), 10, 64)
			if err != nil || offset < 0 || offset >= int64(len(blobBytes)) {
				t.Errorf("invalid resume range %q", rangeHeader)
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			mu.Lock()
			resumeOffsets = append(resumeOffsets, offset)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, len(blobBytes)-1, len(blobBytes)))
			w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)-int(offset)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(blobBytes[offset:])
		default:
			http.NotFound(w, r)
		}
	}))

	firstErr := installHouseModel(context.Background(), api, modelName, io.Discard)
	if firstErr == nil {
		t.Fatal("first install unexpectedly succeeded despite the interrupted response")
	}
	partialPath := filepath.Join(modelsDir, "blobs", "sha256-"+strings.TrimPrefix(blob.Digest, "sha256:")+".partial")
	partialInfo, err := os.Stat(partialPath)
	if err != nil {
		t.Fatalf("partial blob was not retained for resume: %v", err)
	}
	if partialInfo.Size() != 9 {
		t.Fatalf("partial blob size = %d, want 9", partialInfo.Size())
	}
	manifestPath := filepath.Join(modelsDir, filepath.FromSlash(plan.ManifestPath))
	if _, err := os.Stat(manifestPath); !os.IsNotExist(err) {
		t.Fatalf("manifest became visible before blob verification: stat error = %v", err)
	}

	if err := installHouseModel(context.Background(), api, modelName, io.Discard); err != nil {
		t.Fatalf("resumed install failed: %v", err)
	}
	finalBlob := filepath.Join(modelsDir, "blobs", "sha256-"+strings.TrimPrefix(blob.Digest, "sha256:"))
	actual, err := os.ReadFile(finalBlob)
	if err != nil {
		t.Fatal(err)
	}
	if string(actual) != string(blobBytes) {
		t.Fatal("installed model blob does not match source bytes")
	}
	actualManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(actualManifest) != string(manifest) {
		t.Fatal("installed model manifest does not match verified House manifest")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(resumeOffsets) != 1 || resumeOffsets[0] != 9 {
		t.Fatalf("resume offsets = %v, want [9]", resumeOffsets)
	}
}

func TestInstallHouseModelRejectsCorruptBlobWithoutInstallingManifest(t *testing.T) {
	modelName := "qwen3:4b"
	plan, blob, _ := transferFixture(t, modelName, []byte("expected model data"))
	modelsDir := t.TempDir()
	t.Setenv("HOUSE_WORKER_MODELS_DIR", modelsDir)
	api := transferTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/manifest"):
			_ = json.NewEncoder(w).Encode(plan)
		case strings.HasSuffix(r.URL.Path, "/blob"):
			_, _ = w.Write([]byte("corrupt model bytes"))
		default:
			http.NotFound(w, r)
		}
	}))

	err := installHouseModel(context.Background(), api, modelName, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("install error = %v, want SHA-256 verification failure", err)
	}
	manifestPath := filepath.Join(modelsDir, filepath.FromSlash(plan.ManifestPath))
	if _, statErr := os.Stat(manifestPath); !os.IsNotExist(statErr) {
		t.Fatalf("manifest installed after corrupt blob: stat error = %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(modelsDir, "blobs", "sha256-"+strings.TrimPrefix(blob.Digest, "sha256:"))); !os.IsNotExist(statErr) {
		t.Fatalf("corrupt blob installed as complete: stat error = %v", statErr)
	}
}

func TestInstallHouseModelReplacesExistingTagOnlyAfterVerifiedBlobs(t *testing.T) {
	modelName := "qwen3:4b"
	blobBytes := []byte("new verified model data")
	plan, blob, manifest := transferFixture(t, modelName, blobBytes)
	modelsDir := t.TempDir()
	t.Setenv("HOUSE_WORKER_MODELS_DIR", modelsDir)
	manifestPath := filepath.Join(modelsDir, filepath.FromSlash(plan.ManifestPath))
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
		t.Fatal(err)
	}
	oldManifest := []byte(`{"old":"manifest"}`)
	if err := os.WriteFile(manifestPath, oldManifest, 0600); err != nil {
		t.Fatal(err)
	}
	api := transferTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/manifest"):
			_ = json.NewEncoder(w).Encode(plan)
		case strings.HasSuffix(r.URL.Path, "/blob"):
			if r.URL.Query().Get("transfer_id") != plan.TransferID {
				t.Errorf("model blob request omitted its transfer grant")
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
			_, _ = w.Write(blobBytes)
		default:
			http.NotFound(w, r)
		}
	}))

	if err := installHouseModel(context.Background(), api, modelName, io.Discard); err != nil {
		t.Fatalf("model tag update failed: %v", err)
	}
	updated, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(updated) != string(manifest) {
		t.Fatal("model tag did not switch to the new verified manifest")
	}
	installedBlob := filepath.Join(modelsDir, "blobs", "sha256-"+strings.TrimPrefix(blob.Digest, "sha256:"))
	if _, err := os.Stat(installedBlob); err != nil {
		t.Fatalf("new model blob was not installed: %v", err)
	}
}

func TestValidateModelTransferPlanAndName(t *testing.T) {
	plan, _, _ := transferFixture(t, "qwen3:4b", []byte("weights"))
	if _, err := validateModelTransferPlan(plan, "qwen3:4b"); err != nil {
		t.Fatalf("valid plan rejected: %v", err)
	}
	for _, name := range []string{"", "../private", "model/../../secret", "namespace//model", "model with spaces"} {
		if validModelTransferName(name) {
			t.Errorf("unsafe model name %q accepted", name)
		}
	}
	if !validModelTransferName("qwen3:4b") || !validModelTransferName("namespace/model:latest") {
		t.Fatal("valid model tags rejected")
	}
	bad := plan
	bad.TotalBytes++
	if _, err := validateModelTransferPlan(bad, "qwen3:4b"); err == nil {
		t.Fatal("plan with mismatched total size accepted")
	}
	bad = plan
	bad.TransferID = "not-a-transfer-grant"
	if _, err := validateModelTransferPlan(bad, "qwen3:4b"); err == nil {
		t.Fatal("plan with invalid transfer grant accepted")
	}
}
