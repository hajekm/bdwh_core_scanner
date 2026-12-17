package workers

import (
	"bdwh_core_scanner/api"
	"bdwh_core_scanner/logger"
	"bdwh_core_scanner/models"
	"context"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sstallion/go-hid"
	"go.uber.org/zap"
)

type ScanMessage struct {
	ScannerID uuid.UUID
	Text      string
}

type ScanEvent struct {
	ScannerID uuid.UUID `json:"scanner_id"`
	Text      string    `json:"text"`
	Timestamp time.Time `json:"timestamp"`
}

type QRWorker struct {
	scanChan       chan ScanMessage
	quitChan       chan struct{}
	wg             sync.WaitGroup
	activeScanners sync.Map
	manager        *ScannerManager
}

func NewQRWorker(manager *ScannerManager) *QRWorker {
	return &QRWorker{
		scanChan: make(chan ScanMessage, 50),
		quitChan: make(chan struct{}),
		manager:  manager,
	}
}

// ListenForScans reads every scanner port. A port's ID doesn't depend on what is plugged in, so a scan
// is sent with the right ID from the first one on, even before the manager has registered the device.
func (w *QRWorker) ListenForScans() {
	logger.Log.Info("Starting QRWorker on the scanner ports")

	for _, port := range ScannerPorts {
		id := PortID(port.Link)
		logger.Log.Info("Starting listener for scanner port", zap.String("path", port.Link), zap.String("alias", port.Alias), zap.String("id", id.String()))

		ctx, cancel := context.WithCancel(context.Background())
		w.activeScanners.Store(id, cancel)

		w.wg.Add(1)
		go w.listenDevice(ctx, port.Link, id)
	}

	<-w.quitChan

	logger.Log.Info("Stopping QRWorker HID monitor")
	w.activeScanners.Range(func(_, val any) bool {
		val.(context.CancelFunc)()
		return true
	})
	w.wg.Wait()
}

func (w *QRWorker) listenDevice(ctx context.Context, path string, scannerID uuid.UUID) {
	defer w.wg.Done()

	for {
		select {
		case <-ctx.Done():
			return
		default:
			dev, err := hid.OpenPath(path)
			if err != nil {
				logger.Log.Warn("Failed to open HID device, retrying in 2s...", zap.String("path", path), zap.Error(err))
				select {
				case <-time.After(2 * time.Second):
					continue
				case <-ctx.Done():
					return
				}
			}

			logger.Log.Info("HID device connected", zap.String("path", path), zap.String("id", scannerID.String()))
			w.readLoop(ctx, dev, path, scannerID)

			err = dev.Close()
			if err != nil {
				logger.Log.Warn("Failed to close HID device", zap.String("path", path), zap.Error(err))
			}
			logger.Log.Info("HID device disconnected, attempting reconnect...", zap.String("path", path))
			time.Sleep(1 * time.Second)
		}
	}
}

func (w *QRWorker) readLoop(ctx context.Context, dev *hid.Device, path string, scannerID uuid.UUID) {
	buf := make([]byte, 16)
	var dec scanDecoder

	dropPartial := func(partial string) {
		if partial != "" {
			logger.Log.Warn("Dropped an unfinished scan (no Enter in time)", zap.String("path", path), zap.String("partial", partial))
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		default:
			n, err := dev.ReadWithTimeout(buf, 1000)
			if err != nil {
				errMsg := err.Error()

				if strings.Contains(errMsg, "Interrupted system call") {
					continue
				}

				if errMsg == "timeout" || errMsg == "HID API error: timeout" {
					dropPartial(dec.expire(time.Now()))
					continue
				}

				logger.Log.Warn("HID read error (device disconnected?)", zap.String("path", path), zap.Error(err))
				return
			}

			texts, partial := dec.feed(buf[:n], time.Now())
			dropPartial(partial)
			for _, text := range texts {
				select {
				case w.scanChan <- ScanMessage{ScannerID: scannerID, Text: text}:
					logger.Log.Info("Scanned QR", zap.String("path", path), zap.String("code", text))
				case <-ctx.Done():
					return
				}
			}
		}
	}
}

// A scan is typed by the scanner within milliseconds; a line still without its Enter after this pause
// is a read that broke off, and must not be glued to the front of the next scan
const scanGap = 500 * time.Millisecond

// scanDecoder turns the scanner's keyboard reports into scanned lines. A report is
// [modifiers, reserved, key1..key6] and lists every key held down, so a character is a key that wasn't
// down in the previous report: several new keys in one report are all typed, a key held across reports
// only once, and the same character twice needs a release in between, as on a keyboard.
type scanDecoder struct {
	prev [6]byte
	line strings.Builder
	last time.Time
}

// feed decodes one report: the lines finished by Enter, and an unfinished line it dropped because the
// pause before this report was too long
func (d *scanDecoder) feed(report []byte, now time.Time) (texts []string, dropped string) {
	if len(report) < 3 {
		return nil, ""
	}
	dropped = d.expire(now)

	shift := report[0]&0x22 != 0 // left or right shift
	var keys [6]byte
	copy(keys[:], report[2:min(len(report), 8)])

	for _, key := range keys {
		// 1 is the keyboard's "too many keys" error, not a key
		if key <= 1 || d.wasDown(key) {
			continue
		}
		char := decodeHIDKey(key, shift)
		if char == "" {
			continue
		}
		d.last = now
		if char == "\n" {
			if d.line.Len() > 0 {
				texts = append(texts, d.line.String())
				d.line.Reset()
			}
			continue
		}
		d.line.WriteString(char)
	}
	d.prev = keys
	return texts, dropped
}

// expire drops an unfinished line once the scanner has been quiet too long, and returns it
func (d *scanDecoder) expire(now time.Time) string {
	if d.line.Len() == 0 || now.Sub(d.last) <= scanGap {
		return ""
	}
	partial := d.line.String()
	d.line.Reset()
	return partial
}

func (d *scanDecoder) wasDown(key byte) bool {
	for _, k := range d.prev {
		if k == key {
			return true
		}
	}
	return false
}

func decodeHIDKey(code byte, shift bool) string {
	hidMap := map[byte][2]string{
		4: {"a", "A"}, 5: {"b", "B"}, 6: {"c", "C"}, 7: {"d", "D"}, 8: {"e", "E"},
		9: {"f", "F"}, 10: {"g", "G"}, 11: {"h", "H"}, 12: {"i", "I"}, 13: {"j", "J"},
		14: {"k", "K"}, 15: {"l", "L"}, 16: {"m", "M"}, 17: {"n", "N"}, 18: {"o", "O"},
		19: {"p", "P"}, 20: {"q", "Q"}, 21: {"r", "R"}, 22: {"s", "S"}, 23: {"t", "T"},
		24: {"u", "U"}, 25: {"v", "V"}, 26: {"w", "W"}, 27: {"x", "X"}, 28: {"y", "Y"},
		29: {"z", "Z"},
		30: {"1", "!"}, 31: {"2", "@"}, 32: {"3", "#"}, 33: {"4", "$"}, 34: {"5", "%"},
		35: {"6", "^"}, 36: {"7", "&"}, 37: {"8", "*"}, 38: {"9", "("}, 39: {"0", ")"},
		40: {"\n", "\n"},
		44: {" ", " "}, 45: {"-", "_"}, 46: {"=", "+"}, 47: {"[", "{"}, 48: {"]", "}"},
		49: {"\\", "|"}, 51: {";", ":"}, 52: {"'", "\""}, 53: {"`", "~"},
		54: {",", "<"}, 55: {".", ">"}, 56: {"/", "?"},
	}

	if val, ok := hidMap[code]; ok {
		if shift {
			return val[1]
		}
		return val[0]
	}
	return ""
}

func (w *QRWorker) ProcessScans() {
	for {
		select {
		case msg := <-w.scanChan:
			event := ScanEvent{
				ScannerID: msg.ScannerID,
				Text:      msg.Text,
				Timestamp: time.Now(),
			}
			_, err := api.Post[any]("/scans", event)
			if err != nil {
				logger.Log.Error("Failed to send scan to server",
					zap.String("scanner_id", msg.ScannerID.String()),
					zap.Error(err))
			} else {
				logger.Log.Info("Scan sent to server",
					zap.String("scanner_id", msg.ScannerID.String()))
			}
		case <-w.quitChan:
			logger.Log.Info("Stopping QR processor")
			return
		}
	}
}

func (w *QRWorker) GetScanners() []models.ScannerInfo {
	return w.manager.GetScanners()
}

func (w *QRWorker) Stop() {
	close(w.quitChan)
	close(w.scanChan)
}
