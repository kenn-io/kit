package embedgpu

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSelectPacks(t *testing.T) {
	for _, tc := range []struct {
		name, cc string
		driver   int
		tcc, wsl bool
		want     []string
	}{
		{name: "RTX", cc: "12.0", driver: 13050, want: []string{"nvidia-trtrtx", "nvidia-cuda12"}},
		{name: "TCC RTX", cc: "8.9", driver: 13050, tcc: true, want: []string{"nvidia-cuda12"}},
		{name: "A100", cc: "8.0", driver: 12090, want: []string{"nvidia-cuda12"}},
		{name: "H100", cc: "9.0", driver: 12090, want: []string{"nvidia-cuda12"}},
		{name: "B300", cc: "10.3", driver: 13050, want: []string{"nvidia-cuda12"}},
		{name: "Turing", cc: "7.5", driver: 12090, want: []string{"nvidia-cuda12"}},
		{name: "WSL", cc: "12.0", driver: 13050, wsl: true, want: []string{"nvidia-cuda12"}},
		{name: "CUDA 12 RTX driver", cc: "8.6", driver: 12090, want: []string{"nvidia-cuda12"}},
		{name: "old driver", cc: "8.9", driver: 11080, want: []string{}},
		{name: "invalid capability", cc: "invalid", driver: 13050, want: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Report{GOOS: "windows", GOARCH: "amd64", NVIDIA: NVIDIA{
				Driver: "621.47", CUDADriver: tc.driver, WSL: tc.wsl,
				Devices: []Device{{CC: tc.cc, TCC: tc.tcc}},
			}}
			actual, _ := SelectPacks(r)
			assert.Equal(t, tc.want, actual)
		})
	}
}
