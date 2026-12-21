package embedlocal

import "github.com/shirou/gopsutil/v4/mem"

func availableMemory() (uint64, uint64, bool) {
	m, err := mem.VirtualMemory()
	if err != nil {
		return 0, 0, false
	}
	return m.Total, m.Available, true
}
