package workers

import (
	"bdwh_core_scanner/api"
	"bdwh_core_scanner/logger"
	"bdwh_core_scanner/models"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sstallion/go-hid"
	"go.uber.org/zap"
)

// ScannerPort is a USB port a scanner is plugged into, named by the udev rules (99-scanners.rules).
// The port, not the /dev/hidrawN number, is the scanner's identity: hidraw numbers change after a
// reboot or a re-plug, and with them an ID derived from them, which lost the scanner's name and user.
type ScannerPort struct {
	Link  string
	Alias string
}

var ScannerPorts = []ScannerPort{
	{Link: "/dev/scanner_top", Alias: "Scanner 1"},
	{Link: "/dev/scanner_bottom", Alias: "Scanner 2"},
}

// PortID is the scanner ID the server knows a port by; the same on every start
func PortID(link string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(link))
}

func isPortID(id uuid.UUID) bool {
	for _, p := range ScannerPorts {
		if PortID(p.Link) == id {
			return true
		}
	}
	return false
}

type ScannerManager struct {
	mu        sync.RWMutex
	scanners  []models.ScannerInfo
	interval  time.Duration
	stopChan  chan struct{}
	isRunning bool
}

func NewScannerManager(interval time.Duration) *ScannerManager {
	return &ScannerManager{
		interval: interval,
		stopChan: make(chan struct{}),
	}
}

func (m *ScannerManager) Start() {
	if m.isRunning {
		return
	}

	if err := hid.Init(); err != nil {
		logger.Log.Error("CRITICAL: Failed to initialize HID subsystem", zap.Error(err))
		return
	}

	m.isRunning = true
	go m.worker()
}

func (m *ScannerManager) Stop() {
	if !m.isRunning {
		return
	}
	close(m.stopChan)
	m.isRunning = false

	if err := hid.Exit(); err != nil {
		logger.Log.Error("hid.Exit failed", zap.Error(err))
	}
}

func (m *ScannerManager) worker() {
	m.refresh()
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			m.refresh()
		case <-m.stopChan:
			return
		}
	}
}

// refresh finds which ports have a scanner plugged in, with the device details for the server
func (m *ScannerManager) refresh() {
	byPath := map[string]*hid.DeviceInfo{}
	err := hid.Enumerate(0, 0, func(info *hid.DeviceInfo) error {
		byPath[info.Path] = info
		return nil
	})
	if err != nil {
		logger.Log.Error("Enumerate failed", zap.Error(err))
		return
	}

	var devices []models.ScannerInfo
	for _, port := range ScannerPorts {
		realPath, err := filepath.EvalSymlinks(port.Link)
		if err != nil {
			continue // nothing plugged into this port
		}
		s := models.ScannerInfo{
			ID:    PortID(port.Link),
			Alias: port.Alias,
			Paths: []string{port.Link, realPath},
		}
		if info, ok := byPath[realPath]; ok {
			s.VendorID = info.VendorID
			s.ProductID = info.ProductID
			s.BusType = info.BusType.String()
			s.ProductName = info.ProductStr
			s.Serial = info.SerialNbr
		}
		devices = append(devices, s)
	}

	m.mu.Lock()
	m.scanners = devices
	m.mu.Unlock()

	m.syncWithAPI()
}

func (m *ScannerManager) GetScanners() []models.ScannerInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cp := make([]models.ScannerInfo, len(m.scanners))
	copy(cp, m.scanners)
	return cp
}

// syncWithAPI registers a plugged-in scanner the server doesn't know yet, and removes devices that
// aren't one of the ports: rows of the old hidraw-based IDs. A port's device is never removed, not even
// while its scanner is unplugged, so its name and user survive a re-plug.
func (m *ScannerManager) syncWithAPI() {
	remote, err := api.Get[[]models.ScannerInfo]("/devices")
	if err != nil {
		logger.Log.Error("failed to fetch devices from API", zap.Error(err))
		return
	}

	known := map[uuid.UUID]bool{}
	for _, s := range *remote {
		known[s.ID] = true
		if !isPortID(s.ID) {
			logger.Log.Info("Removing a device that isn't a scanner port", zap.String("id", s.ID.String()), zap.String("alias", s.Alias))
			if err := api.Delete("/devices/" + s.ID.String()); err != nil {
				logger.Log.Error("Failed to DELETE device", zap.String("id", s.ID.String()), zap.Error(err))
			}
		}
	}

	for _, dev := range m.GetScanners() {
		if known[dev.ID] {
			continue
		}
		logger.Log.Info("new scanner port detected, sending POST", zap.String("id", dev.ID.String()), zap.String("alias", dev.Alias))
		if _, err := api.Post[models.ScannerInfo]("/devices", dev); err != nil {
			logger.Log.Error("failed to POST new device", zap.String("id", dev.ID.String()), zap.Error(err))
		}
	}
}
