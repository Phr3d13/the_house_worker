package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var vulkanDevicePattern = regexp.MustCompile(`(?m)^\s*deviceName\s*=\s*(.+?)\s*$`)
var pciVendorPattern = regexp.MustCompile(`(?i)VEN_([0-9a-f]{4})`)

func hardwareCommand(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}

func collectGPU() gpuInfo {
	info := gpuInfo{Status: "unknown", Source: "native-hardware-probes", Devices: []gpuDevice{}}

	switch runtime.GOOS {
	case "linux":
		info.Devices = append(info.Devices, collectLinuxGPUDevices()...)
	case "windows":
		info.Devices = append(info.Devices, collectWindowsGPUDevices()...)
	case "darwin":
		info.Devices = append(info.Devices, collectMacGPUDevices()...)
	}

	if output, err := hardwareCommand("nvidia-smi",
		"--query-gpu=name,memory.total,memory.free,memory.used,utilization.gpu,temperature.gpu,driver_version",
		"--format=csv,noheader,nounits"); err == nil {
		for _, device := range parseNvidiaSMI(string(output)) {
			info.Devices = mergeGPUDevice(info.Devices, device)
		}
	}

	if output, err := hardwareCommand("vulkaninfo", "--summary"); err == nil {
		names := parseVulkanDeviceNames(string(output))
		if len(names) > 0 {
			for _, name := range names {
				device := gpuDevice{Name: name, Vendor: inferGPUVendor(name), Backends: []string{"vulkan"}}
				info.Devices = mergeGPUDevice(info.Devices, device)
			}
		}
	}

	if runtime.GOOS == "linux" {
		if output, err := hardwareCommand("rocminfo"); err == nil && regexp.MustCompile(`(?i)gfx[0-9a-z]+`).Match(output) {
			for index := range info.Devices {
				if info.Devices[index].Vendor == "amd" {
					info.Devices[index].Backends = appendUnique(info.Devices[index].Backends, "rocm")
				}
			}
		}
	}

	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		found := false
		for _, device := range info.Devices {
			if device.Vendor == "apple" {
				found = true
			}
		}
		if !found {
			info.Devices = append(info.Devices, gpuDevice{
				Name: "Apple Silicon GPU", Vendor: "apple", Backends: []string{"metal"},
			})
		}
	}

	for index := range info.Devices {
		if info.Devices[index].Vendor == "nvidia" &&
			containsString(info.Devices[index].Backends, "cuda") {
			// CUDA is a vendor-specific backend; Vulkan remains an optional alternative.
		}
		sortStrings(info.Devices[index].Backends)
	}
	if len(info.Devices) > 0 {
		info.Status = "available"
	} else {
		info.Status = "unknown"
	}
	return info
}

func parseNvidiaSMI(output string) []gpuDevice {
	rows, err := csv.NewReader(bytes.NewBufferString(output)).ReadAll()
	if err != nil {
		return nil
	}
	devices := make([]gpuDevice, 0, len(rows))
	for _, row := range rows {
		if len(row) < 7 {
			continue
		}
		device := gpuDevice{
			Name: strings.TrimSpace(row[0]), Vendor: "nvidia",
			VendorID: "10de", Backends: []string{"cuda"},
			DriverVersion: strings.TrimSpace(row[6]),
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(row[1]), 10, 64); err == nil {
			device.MemoryTotalBytes = n * 1024 * 1024
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(row[2]), 10, 64); err == nil {
			device.MemoryFreeBytes = n * 1024 * 1024
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(row[3]), 10, 64); err == nil {
			device.MemoryUsedBytes = n * 1024 * 1024
		}
		if n, err := strconv.ParseFloat(strings.TrimSpace(row[4]), 64); err == nil && n >= 0 && n <= 100 {
			device.UtilizationPercent = &n
		}
		if n, err := strconv.ParseFloat(strings.TrimSpace(row[5]), 64); err == nil && n >= -20 && n <= 150 {
			device.TemperatureCelsius = &n
		}
		if device.Name != "" {
			devices = append(devices, device)
		}
	}
	return devices
}

func collectLinuxGPUDevices() []gpuDevice {
	paths, _ := filepath.Glob("/sys/class/drm/card[0-9]*/device/vendor")
	devices := make([]gpuDevice, 0, len(paths))
	for _, vendorPath := range paths {
		vendorID := strings.TrimSpace(readHardwareText(vendorPath))
		deviceDir := filepath.Dir(vendorPath)
		deviceID := strings.TrimSpace(readHardwareText(filepath.Join(deviceDir, "device")))
		driver := ""
		if target, err := filepath.EvalSymlinks(filepath.Join(deviceDir, "driver")); err == nil {
			driver = filepath.Base(target)
		}
		vendor := pciVendorName(vendorID)
		if vendor == "" {
			continue
		}
		name := strings.TrimSpace(readHardwareText(filepath.Join(deviceDir, "product_name")))
		if name == "" {
			name = strings.TrimSpace(readHardwareText(filepath.Join(deviceDir, "label")))
		}
		if name == "" {
			name = strings.ToUpper(strings.TrimPrefix(vendorID, "0x")) + ":" +
				strings.ToUpper(strings.TrimPrefix(deviceID, "0x"))
		}
		device := gpuDevice{
			Name: name, Vendor: vendor,
			VendorID: strings.TrimPrefix(strings.ToLower(vendorID), "0x"),
			DeviceID: strings.TrimPrefix(strings.ToLower(deviceID), "0x"),
			Driver:   driver,
		}
		if value := readHardwareText(filepath.Join(deviceDir, "mem_info_vram_total")); value != "" {
			device.MemoryTotalBytes, _ = strconv.ParseUint(strings.TrimSpace(value), 10, 64)
		}
		if value := readHardwareText(filepath.Join(deviceDir, "mem_info_vram_used")); value != "" {
			device.MemoryUsedBytes, _ = strconv.ParseUint(strings.TrimSpace(value), 10, 64)
			if device.MemoryTotalBytes >= device.MemoryUsedBytes {
				device.MemoryFreeBytes = device.MemoryTotalBytes - device.MemoryUsedBytes
			}
		}
		if value := readHardwareText(filepath.Join(deviceDir, "gpu_busy_percent")); value != "" {
			if n, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && n >= 0 && n <= 100 {
				device.UtilizationPercent = &n
			}
		}
		devices = mergeGPUDevice(devices, device)
	}
	return devices
}

func collectWindowsGPUDevices() []gpuDevice {
	script := "$ErrorActionPreference='Stop'; Get-CimInstance Win32_VideoController | Select-Object Name,PNPDeviceID,DriverVersion,AdapterRAM | ConvertTo-Json -Compress"
	output, err := hardwareCommand("powershell", "-NoProfile", "-NonInteractive", "-Command", script)
	if err != nil {
		return nil
	}
	var rows []struct {
		Name          string `json:"Name"`
		PNPDeviceID   string `json:"PNPDeviceID"`
		DriverVersion string `json:"DriverVersion"`
		AdapterRAM    uint64 `json:"AdapterRAM"`
	}
	if err := json.Unmarshal(output, &rows); err != nil {
		var row struct {
			Name          string `json:"Name"`
			PNPDeviceID   string `json:"PNPDeviceID"`
			DriverVersion string `json:"DriverVersion"`
			AdapterRAM    uint64 `json:"AdapterRAM"`
		}
		if singleErr := json.Unmarshal(output, &row); singleErr != nil {
			return nil
		}
		rows = append(rows, row)
	}
	devices := make([]gpuDevice, 0, len(rows))
	for _, row := range rows {
		vendor := "unknown"
		vendorID := ""
		if match := pciVendorPattern.FindStringSubmatch(row.PNPDeviceID); len(match) == 2 {
			vendorID = strings.ToLower(match[1])
			vendor = pciVendorName(vendorID)
		}
		device := gpuDevice{
			Name: strings.TrimSpace(row.Name), Vendor: vendor, VendorID: vendorID,
			DriverVersion:    strings.TrimSpace(row.DriverVersion),
			MemoryTotalBytes: row.AdapterRAM,
		}
		devices = mergeGPUDevice(devices, device)
	}
	return devices
}

func collectMacGPUDevices() []gpuDevice {
	output, err := hardwareCommand("system_profiler", "SPDisplaysDataType", "-json")
	if err != nil {
		return nil
	}
	var payload struct {
		Displays []struct {
			Name  string `json:"_name"`
			Model string `json:"sppci_model"`
			VRAM  string `json:"spdisplays_vram"`
		} `json:"SPDisplaysDataType"`
	}
	if err := json.Unmarshal(output, &payload); err != nil {
		return nil
	}
	devices := make([]gpuDevice, 0, len(payload.Displays))
	for _, display := range payload.Displays {
		name := strings.TrimSpace(display.Model)
		if name == "" {
			name = strings.TrimSpace(display.Name)
		}
		vendor := inferGPUVendor(name)
		if vendor == "" {
			vendor = "apple"
		}
		device := gpuDevice{Name: name, Vendor: vendor}
		if vendor == "apple" && runtime.GOARCH == "arm64" {
			device.Backends = append(device.Backends, "metal")
		}
		devices = mergeGPUDevice(devices, device)
	}
	return devices
}

func parseVulkanDeviceNames(output string) []string {
	matches := vulkanDevicePattern.FindAllStringSubmatch(output, -1)
	names := make([]string, 0, len(matches))
	for _, match := range matches {
		if len(match) == 2 && strings.TrimSpace(match[1]) != "" {
			names = appendUnique(names, strings.TrimSpace(match[1]))
		}
	}
	return names
}

func pciVendorName(value string) string {
	switch strings.ToLower(strings.TrimPrefix(value, "0x")) {
	case "10de":
		return "nvidia"
	case "1002":
		return "amd"
	case "8086":
		return "intel"
	default:
		return ""
	}
}

func inferGPUVendor(name string) string {
	value := strings.ToLower(name)
	switch {
	case strings.Contains(value, "nvidia"), strings.Contains(value, "geforce"), strings.Contains(value, "quadro"):
		return "nvidia"
	case strings.Contains(value, "amd"), strings.Contains(value, "radeon"):
		return "amd"
	case strings.Contains(value, "intel"), strings.Contains(value, "arc"):
		return "intel"
	case strings.Contains(value, "apple"), strings.Contains(value, "m1"), strings.Contains(value, "m2"),
		strings.Contains(value, "m3"), strings.Contains(value, "m4"), strings.Contains(value, "m5"):
		return "apple"
	default:
		return "unknown"
	}
}

func mergeGPUDevice(devices []gpuDevice, incoming gpuDevice) []gpuDevice {
	for index := range devices {
		existing := &devices[index]
		sameVendor := existing.Vendor == incoming.Vendor
		sameID := existing.VendorID != "" && incoming.VendorID != "" &&
			existing.VendorID == incoming.VendorID && existing.DeviceID != "" &&
			existing.DeviceID == incoming.DeviceID
		sameName := existing.Name != "" && incoming.Name != "" &&
			strings.EqualFold(existing.Name, incoming.Name)
		if sameVendor && (sameID || sameName) {
			if existing.Name == "" || strings.Contains(existing.Name, ":") {
				existing.Name = incoming.Name
			}
			if existing.Driver == "" {
				existing.Driver = incoming.Driver
			}
			if existing.DriverVersion == "" {
				existing.DriverVersion = incoming.DriverVersion
			}
			if existing.MemoryTotalBytes == 0 {
				existing.MemoryTotalBytes = incoming.MemoryTotalBytes
			}
			if existing.MemoryFreeBytes == 0 {
				existing.MemoryFreeBytes = incoming.MemoryFreeBytes
			}
			if existing.MemoryUsedBytes == 0 {
				existing.MemoryUsedBytes = incoming.MemoryUsedBytes
			}
			if incoming.UtilizationPercent != nil {
				existing.UtilizationPercent = incoming.UtilizationPercent
			}
			if incoming.TemperatureCelsius != nil {
				existing.TemperatureCelsius = incoming.TemperatureCelsius
			}
			for _, backend := range incoming.Backends {
				existing.Backends = appendUnique(existing.Backends, backend)
			}
			return devices
		}
	}
	devices = append(devices, incoming)
	return devices
}

func appendUnique(values []string, value string) []string {
	if strings.TrimSpace(value) == "" || containsString(values, value) {
		return values
	}
	return append(values, value)
}

func containsString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func sortStrings(values []string) {
	for index := 1; index < len(values); index++ {
		value := values[index]
		cursor := index - 1
		for cursor >= 0 && values[cursor] > value {
			values[cursor+1] = values[cursor]
			cursor--
		}
		values[cursor+1] = value
	}
}

func readHardwareText(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func collectComputeBackends(gpu gpuInfo) computeInfo {
	backends := []string{"cpu"}
	for _, device := range gpu.Devices {
		for _, backend := range device.Backends {
			backends = appendUnique(backends, backend)
		}
	}
	sortStrings(backends)
	return computeInfo{AvailableBackends: backends}
}

func collectCPUModel() string {
	switch runtime.GOOS {
	case "linux":
		data, err := os.ReadFile("/proc/cpuinfo")
		if err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				key, value, ok := strings.Cut(line, ":")
				if ok && (strings.TrimSpace(key) == "model name" || strings.TrimSpace(key) == "Hardware") {
					if model := strings.TrimSpace(value); model != "" {
						return model
					}
				}
			}
		}
	case "windows":
		output, err := hardwareCommand("powershell", "-NoProfile", "-NonInteractive", "-Command",
			"(Get-CimInstance Win32_Processor | Select-Object -First 1 -ExpandProperty Name)")
		if err == nil {
			return strings.TrimSpace(string(output))
		}
	case "darwin":
		for _, key := range []string{"machdep.cpu.brand_string", "machdep.cpu.brand"} {
			output, err := hardwareCommand("sysctl", "-n", key)
			if err == nil && strings.TrimSpace(string(output)) != "" {
				return strings.TrimSpace(string(output))
			}
		}
	}
	return ""
}
