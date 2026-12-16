package main

import "testing"

func TestParseNvidiaSMIReportsCUDADeviceAndDriver(t *testing.T) {
	output := "NVIDIA GeForce RTX 3070 Ti, 8192, 4096, 4096, 55, 48, 550.90\n"
	devices := parseNvidiaSMI(output)
	if len(devices) != 1 {
		t.Fatalf("parsed %d NVIDIA devices, want 1", len(devices))
	}
	device := devices[0]
	if device.Vendor != "nvidia" || device.VendorID != "10de" {
		t.Fatalf("unexpected NVIDIA identity: %#v", device)
	}
	if device.Name != "NVIDIA GeForce RTX 3070 Ti" || device.DriverVersion != "550.90" {
		t.Fatalf("unexpected NVIDIA device metadata: %#v", device)
	}
	if device.MemoryTotalBytes != 8192*1024*1024 || device.MemoryFreeBytes != 4096*1024*1024 {
		t.Fatalf("unexpected NVIDIA memory values: %#v", device)
	}
	if len(device.Backends) != 1 || device.Backends[0] != "cuda" {
		t.Fatalf("CUDA capability missing: %#v", device.Backends)
	}
}

func TestParseVulkanDeviceNames(t *testing.T) {
	output := `==========
Devices:
GPU0:
	deviceName        = Intel(R) Arc(TM) A770 Graphics
GPU1:
	deviceName        = AMD Radeon RX 7900 XTX
`
	names := parseVulkanDeviceNames(output)
	if len(names) != 2 || names[0] != "Intel(R) Arc(TM) A770 Graphics" ||
		names[1] != "AMD Radeon RX 7900 XTX" {
		t.Fatalf("unexpected Vulkan device names: %#v", names)
	}
}

func TestInferGPUVendorAndPCIVendorNames(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"NVIDIA GeForce RTX 3070 Ti", "nvidia"},
		{"AMD Radeon RX 7900 XTX", "amd"},
		{"Intel Arc A770", "intel"},
		{"Apple M3 GPU", "apple"},
		{"Generic display adapter", "unknown"},
	}
	for _, testCase := range tests {
		if got := inferGPUVendor(testCase.input); got != testCase.want {
			t.Errorf("inferGPUVendor(%q) = %q, want %q", testCase.input, got, testCase.want)
		}
	}
	for input, want := range map[string]string{
		"0x10de": "nvidia", "1002": "amd", "0x8086": "intel", "0xffff": "",
	} {
		if got := pciVendorName(input); got != want {
			t.Errorf("pciVendorName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestMergeGPUDeviceCombinesDiscoverySources(t *testing.T) {
	devices := []gpuDevice{{
		Name: "1002:744c", Vendor: "amd", VendorID: "1002", DeviceID: "744c",
		Driver: "amdgpu",
	}}
	devices = mergeGPUDevice(devices, gpuDevice{
		Name: "AMD Radeon RX 7900 XTX", Vendor: "amd", VendorID: "1002", DeviceID: "744c",
		DriverVersion: "6.8", Backends: []string{"vulkan", "rocm"},
	})
	if len(devices) != 1 {
		t.Fatalf("merge created %d entries, want one: %#v", len(devices), devices)
	}
	device := devices[0]
	if device.Name != "AMD Radeon RX 7900 XTX" || device.Driver != "amdgpu" ||
		device.DriverVersion != "6.8" || !containsString(device.Backends, "vulkan") ||
		!containsString(device.Backends, "rocm") {
		t.Fatalf("discovery sources were not merged: %#v", device)
	}
}

func TestComputeBackendInventoryAlwaysIncludesCPU(t *testing.T) {
	result := collectComputeBackends(gpuInfo{Status: "unknown"})
	if len(result.AvailableBackends) != 1 || result.AvailableBackends[0] != "cpu" {
		t.Fatalf("CPU fallback missing from backend inventory: %#v", result.AvailableBackends)
	}

	result = collectComputeBackends(gpuInfo{Devices: []gpuDevice{
		{Backends: []string{"cuda", "vulkan"}},
		{Backends: []string{"rocm", "vulkan"}},
	}})
	for _, backend := range []string{"cpu", "cuda", "rocm", "vulkan"} {
		if !containsString(result.AvailableBackends, backend) {
			t.Errorf("backend %q missing from inventory: %#v", backend, result.AvailableBackends)
		}
	}
}
