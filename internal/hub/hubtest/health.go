package hubtest

import (
	"context"
	"sync"

	"github.com/koficodedat/idem/internal/hub/core"
)

// Health is a core.HealthSource the test steers: Docker answers and the disk has room until a test says otherwise.
type Health struct {
	mu    sync.Mutex
	v     core.Vitals
	reads int
}

// NewHealth returns a source that reports a healthy machine with 100 GiB free.
func NewHealth() *Health {
	return &Health{v: core.Vitals{DockerOK: true, FreeKnown: true, FreeBytes: 100 << 30}}
}

// Read implements core.HealthSource.
func (h *Health) Read(context.Context) core.Vitals {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reads++
	return h.v
}

// Reads is how many times the engine has asked.
func (h *Health) Reads() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reads
}

// DockerDown makes Docker stop answering.
func (h *Health) DockerDown() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.v.DockerOK, h.v.DockerErr = false, "cannot connect to the Docker daemon"
}

// DockerUp makes Docker answer again.
func (h *Health) DockerUp() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.v.DockerOK, h.v.DockerErr = true, ""
}

// SetFree sets the free space the volumes report, in GiB.
func (h *Health) SetFree(gib float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.v.FreeKnown, h.v.FreeBytes = true, uint64(gib*(1<<30))
}

// DiskHung makes one volume stop answering (true) or answer again (false). The room of the others stays as SetFree says.
func (h *Health) DiskHung(hung bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.v.DiskHung = hung
}

// FreeUnknown makes the free space unreadable.
func (h *Health) FreeUnknown() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.v.FreeKnown, h.v.FreeBytes = false, 0
}

var _ core.HealthSource = (*Health)(nil)
