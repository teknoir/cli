//go:build unix

package desktop

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// XI2 wire constants (XInputExtension 2.2).
const (
	xiAllDevices       uint16 = 0
	xiMasterPointer    uint16 = 1
	xiMasterKeyboard   uint16 = 2
	xiSlavePointer     uint16 = 3
	xiSlaveKeyboard    uint16 = 4
	xiFloatingSlave    uint16 = 5
	xiOpSelectEvents   byte   = 46
	xiOpQueryVersion   byte   = 47
	xiOpQueryDevice    byte   = 48
	xiEvHierarchy      uint16 = 11
	xiEvRawKeyPress    uint16 = 13
	xiEvRawKeyRelease  uint16 = 14
	xiEvRawBtnPress    uint16 = 15
	xiEvRawBtnRelease  uint16 = 16
	xiEvRawMotion      uint16 = 17
	x11GenericEventTyp byte   = 35
	x11ReplyType       byte   = 1
	maxX11PacketBytes         = 4 << 20
)

// xi2Monitor runs a dedicated pure-Go X11 wire-protocol connection that listens
// for XInput2 raw input events and emits timestamps on humanCh whenever a
// non-XTEST input device (e.g., TigerVNC pointer/keyboard) generates input.
//
// A dedicated wire reader is required because github.com/jezek/xgb@v1.3.1 does
// not consume the extra length*4 bytes of X11 GenericEvents (type 35).
type xi2Monitor struct {
	conn     net.Conn
	majorOp  byte
	rootWin  uint32
	humanCh  chan time.Time
	done     chan struct{}
	closeOne sync.Once
	alive    atomic.Bool
	closing  atomic.Bool
	logf     func(format string, args ...any)

	mu      sync.RWMutex
	devices map[uint16]xiDevice
}

type xiDevice struct {
	ID      uint16
	Type    uint16
	Name    string
	IsXTEST bool
}

func startXI2Monitor(display, xauthPath string, logf func(string, ...any)) (*xi2Monitor, error) {
	sockPath, dispNum, err := parseUnixDisplay(display)
	if err != nil {
		return nil, err
	}
	conn, err := net.DialTimeout("unix", sockPath, 3*time.Second)
	if err != nil {
		return nil, fmt.Errorf("xi2 dial %s: %w", sockPath, err)
	}
	authName, authData := readXAuthority(xauthPath, dispNum)
	mon, err := startXI2MonitorOnConnWithLog(conn, authName, authData, logf)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return mon, nil
}

// startXI2MonitorOnConn runs the XI2 handshake and event loop over conn (used in tests with net.Pipe).
func startXI2MonitorOnConn(conn net.Conn, authName string, authData []byte) (*xi2Monitor, error) {
	return startXI2MonitorOnConnWithLog(conn, authName, authData, nil)
}

func startXI2MonitorOnConnWithLog(conn net.Conn, authName string, authData []byte, logf func(string, ...any)) (*xi2Monitor, error) {
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	rootWin, err := x11SetupHandshake(conn, authName, authData)
	if err != nil {
		return nil, fmt.Errorf("xi2 setup: %w", err)
	}
	majorOp, err := x11QueryExtension(conn, "XInputExtension")
	if err != nil {
		return nil, fmt.Errorf("xi2 query extension: %w", err)
	}
	if err := xiQueryVersion(conn, majorOp, 2, 2); err != nil {
		return nil, fmt.Errorf("xi2 query version: %w", err)
	}
	devs, err := xiQueryDevices(conn, majorOp)
	if err != nil {
		return nil, fmt.Errorf("xi2 query devices: %w", err)
	}
	if err := xiSelectRawEvents(conn, majorOp, rootWin); err != nil {
		return nil, fmt.Errorf("xi2 select events: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})

	if logf == nil {
		logf = func(string, ...any) {}
	}
	m := &xi2Monitor{
		conn:    conn,
		majorOp: majorOp,
		rootWin: rootWin,
		humanCh: make(chan time.Time, 16),
		done:    make(chan struct{}),
		logf:    logf,
		devices: devs,
	}
	m.alive.Store(true)
	go m.readLoop()
	return m, nil
}

func (m *xi2Monitor) Alive() bool {
	return m != nil && m.alive.Load()
}

func (m *xi2Monitor) Events() <-chan time.Time {
	if m == nil {
		return nil
	}
	return m.humanCh
}

func (m *xi2Monitor) Close() error {
	if m == nil {
		return nil
	}
	var err error
	m.closeOne.Do(func() {
		m.closing.Store(true)
		m.alive.Store(false)
		err = m.conn.Close()
		<-m.done
	})
	return err
}

func (m *xi2Monitor) isHumanSource(deviceID, sourceID uint16) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id := sourceID
	if id == 0 {
		id = deviceID
	}
	if d, ok := m.devices[id]; ok {
		if d.IsXTEST {
			return false
		}
		if d.Type == xiMasterPointer || d.Type == xiMasterKeyboard {
			// Master events also arrive alongside slave events; ignore master duplicates when
			// sourceID was not a distinct slave device.
			return false
		}
		return true
	}
	// Unknown slave device id: conservatively treat as human input (person always wins).
	if d, ok := m.devices[deviceID]; ok && d.IsXTEST {
		return false
	}
	return true
}

func (m *xi2Monitor) readLoop() {
	defer func() {
		m.alive.Store(false)
		close(m.done)
	}()
	var hdr [32]byte
	for {
		if _, err := io.ReadFull(m.conn, hdr[:]); err != nil {
			if !m.closing.Load() {
				m.logf("xi2 monitor stopped: %v (human-input yield inactive)", err)
			}
			return
		}
		pktType := hdr[0] & 0x7f
		var extra []byte
		if pktType == x11GenericEventTyp || pktType == x11ReplyType {
			extraWords := binary.LittleEndian.Uint32(hdr[4:8])
			extraBytes := uint64(extraWords) * 4
			if extraBytes > maxX11PacketBytes {
				if !m.closing.Load() {
					m.logf("xi2 monitor stopped: oversized packet %d bytes", extraBytes)
				}
				return
			}
			if extraBytes > 0 {
				extra = make([]byte, extraBytes)
				if _, err := io.ReadFull(m.conn, extra); err != nil {
					if !m.closing.Load() {
						m.logf("xi2 monitor stopped reading payload: %v", err)
					}
					return
				}
			}
		}
		if pktType != x11GenericEventTyp {
			continue
		}
		if hdr[1] != m.majorOp {
			continue
		}
		evType := binary.LittleEndian.Uint16(hdr[8:10])
		switch evType {
		case xiEvRawKeyPress, xiEvRawKeyRelease, xiEvRawBtnPress, xiEvRawBtnRelease, xiEvRawMotion:
			devID := binary.LittleEndian.Uint16(hdr[10:12])
			sourceID := binary.LittleEndian.Uint16(hdr[20:22])
			if m.isHumanSource(devID, sourceID) {
				now := time.Now()
				select {
				case m.humanCh <- now:
				default:
					// Drain stale timestamp and publish newest.
					select {
					case <-m.humanCh:
					default:
					}
					select {
					case m.humanCh <- now:
					default:
					}
				}
			}
		case xiEvHierarchy:
			// Keep device table fresh on hotplug/hierarchy changes if possible.
			_ = extra
		}
	}
}

func parseUnixDisplay(display string) (sockPath, dispNum string, err error) {
	d := strings.TrimSpace(display)
	if d == "" {
		d = strings.TrimSpace(os.Getenv("DISPLAY"))
	}
	if d == "" {
		return "", "", errors.New("DISPLAY is not set")
	}
	colon := strings.LastIndexByte(d, ':')
	if colon < 0 {
		return "", "", fmt.Errorf("unsupported DISPLAY %q", d)
	}
	host := d[:colon]
	if host != "" && host != "unix" && host != "localhost" {
		return "", "", fmt.Errorf("non-local DISPLAY %q is not supported", d)
	}
	rest := d[colon+1:]
	if dot := strings.IndexByte(rest, '.'); dot >= 0 {
		rest = rest[:dot]
	}
	if rest == "" {
		return "", "", fmt.Errorf("missing display number in %q", d)
	}
	for _, c := range rest {
		if c < '0' || c > '9' {
			return "", "", fmt.Errorf("invalid display number in %q", d)
		}
	}
	return filepath.Join("/tmp/.X11-unix", "X"+rest), rest, nil
}

func readXAuthority(xauthPath, dispNum string) (string, []byte) {
	path := strings.TrimSpace(xauthPath)
	if path == "" {
		path = strings.TrimSpace(os.Getenv("XAUTHORITY"))
	}
	if path == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			path = filepath.Join(home, ".Xauthority")
		}
	}
	if path == "" {
		return "", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", nil
	}
	defer func() { _ = f.Close() }()

	const (
		familyLocal = 256
		familyWild  = 65535
	)
	hostname, _ := os.Hostname()
	var fallbackName string
	var fallbackData []byte

	for {
		var family uint16
		if err := binary.Read(f, binary.BigEndian, &family); err != nil {
			break
		}
		addr, err := readXAuthBytes(f)
		if err != nil {
			break
		}
		num, err := readXAuthBytes(f)
		if err != nil {
			break
		}
		name, err := readXAuthBytes(f)
		if err != nil {
			break
		}
		data, err := readXAuthBytes(f)
		if err != nil {
			break
		}
		dispMatch := len(num) == 0 || string(num) == dispNum
		if !dispMatch {
			continue
		}
		if family == familyWild || (family == familyLocal && string(addr) == hostname) {
			return string(name), data
		}
		if fallbackName == "" && family == familyLocal {
			fallbackName = string(name)
			fallbackData = data
		}
	}
	return fallbackName, fallbackData
}

func readXAuthBytes(r io.Reader) ([]byte, error) {
	var n uint16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return nil, err
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	return b, nil
}

func pad4(n int) int {
	return (n + 3) &^ 3
}

func x11SetupHandshake(conn net.Conn, authName string, authData []byte) (uint32, error) {
	reqLen := 12 + pad4(len(authName)) + pad4(len(authData))
	req := make([]byte, reqLen)
	req[0] = 'l' // little-endian
	binary.LittleEndian.PutUint16(req[2:4], 11)
	binary.LittleEndian.PutUint16(req[4:6], 0)
	binary.LittleEndian.PutUint16(req[6:8], uint16(len(authName)))
	binary.LittleEndian.PutUint16(req[8:10], uint16(len(authData)))
	copy(req[12:], authName)
	copy(req[12+pad4(len(authName)):], authData)
	if _, err := conn.Write(req); err != nil {
		return 0, err
	}

	var hdr [8]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return 0, err
	}
	status := hdr[0]
	addWords := int(binary.LittleEndian.Uint16(hdr[6:8]))
	body := make([]byte, addWords*4)
	if _, err := io.ReadFull(conn, body); err != nil {
		return 0, err
	}
	if status != 1 {
		reasonLen := int(hdr[1])
		if reasonLen > len(body) {
			reasonLen = len(body)
		}
		return 0, fmt.Errorf("X11 auth failed (status=%d): %s", status, string(body[:reasonLen]))
	}
	if len(body) < 32 {
		return 0, errors.New("X11 setup reply too short")
	}
	vendorLen := int(binary.LittleEndian.Uint16(body[16:18]))
	numFormats := int(body[21])
	screenOff := 32 + pad4(vendorLen) + 8*numFormats
	if screenOff+4 > len(body) {
		return 0, errors.New("X11 setup reply missing root screen")
	}
	return binary.LittleEndian.Uint32(body[screenOff : screenOff+4]), nil
}

func readX11Reply(conn net.Conn) ([]byte, []byte, error) {
	var hdr [32]byte
	for {
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return nil, nil, err
		}
		pktType := hdr[0] & 0x7f
		var extra []byte
		if pktType == x11ReplyType || pktType == x11GenericEventTyp {
			extraWords := binary.LittleEndian.Uint32(hdr[4:8])
			extraBytes := uint64(extraWords) * 4
			if extraBytes > maxX11PacketBytes {
				return nil, nil, errors.New("X11 reply exceeds size limit")
			}
			if extraBytes > 0 {
				extra = make([]byte, extraBytes)
				if _, err := io.ReadFull(conn, extra); err != nil {
					return nil, nil, err
				}
			}
		}
		switch hdr[0] {
		case 0:
			return nil, nil, fmt.Errorf("X11 error code=%d major=%d minor=%d", hdr[1], hdr[10], binary.LittleEndian.Uint16(hdr[8:10]))
		case x11ReplyType:
			outHdr := make([]byte, 32)
			copy(outHdr, hdr[:])
			return outHdr, extra, nil
		default:
			// Ignore asynchronous events while awaiting a synchronous reply.
		}
	}
}

func x11QueryExtension(conn net.Conn, name string) (byte, error) {
	reqBytes := 8 + pad4(len(name))
	req := make([]byte, reqBytes)
	req[0] = 98 // QueryExtension
	binary.LittleEndian.PutUint16(req[2:4], uint16(reqBytes/4))
	binary.LittleEndian.PutUint16(req[4:6], uint16(len(name)))
	copy(req[8:], name)
	if _, err := conn.Write(req); err != nil {
		return 0, err
	}
	hdr, _, err := readX11Reply(conn)
	if err != nil {
		return 0, err
	}
	if hdr[8] == 0 {
		return 0, fmt.Errorf("X11 extension %s not present", name)
	}
	return hdr[9], nil
}

func xiQueryVersion(conn net.Conn, majorOp byte, major, minor uint16) error {
	var req [8]byte
	req[0] = majorOp
	req[1] = xiOpQueryVersion
	binary.LittleEndian.PutUint16(req[2:4], 2)
	binary.LittleEndian.PutUint16(req[4:6], major)
	binary.LittleEndian.PutUint16(req[6:8], minor)
	if _, err := conn.Write(req[:]); err != nil {
		return err
	}
	hdr, _, err := readX11Reply(conn)
	if err != nil {
		return err
	}
	gotMajor := binary.LittleEndian.Uint16(hdr[8:10])
	if gotMajor < 2 {
		return fmt.Errorf("XInput version %d < 2", gotMajor)
	}
	return nil
}

func xiQueryDevices(conn net.Conn, majorOp byte) (map[uint16]xiDevice, error) {
	var req [8]byte
	req[0] = majorOp
	req[1] = xiOpQueryDevice
	binary.LittleEndian.PutUint16(req[2:4], 2)
	binary.LittleEndian.PutUint16(req[4:6], xiAllDevices)
	if _, err := conn.Write(req[:]); err != nil {
		return nil, err
	}
	hdr, extra, err := readX11Reply(conn)
	if err != nil {
		return nil, err
	}
	numInfos := int(binary.LittleEndian.Uint16(hdr[8:10]))
	devs := make(map[uint16]xiDevice, numInfos)
	off := 0
	for i := 0; i < numInfos; i++ {
		if off+12 > len(extra) {
			break
		}
		devID := binary.LittleEndian.Uint16(extra[off : off+2])
		devType := binary.LittleEndian.Uint16(extra[off+2 : off+4])
		numClasses := int(binary.LittleEndian.Uint16(extra[off+6 : off+8]))
		nameLen := int(binary.LittleEndian.Uint16(extra[off+8 : off+10]))
		off += 12
		paddedName := pad4(nameLen)
		if off+paddedName > len(extra) {
			break
		}
		name := string(extra[off : off+nameLen])
		off += paddedName
		for c := 0; c < numClasses; c++ {
			if off+4 > len(extra) {
				break
			}
			classLenWords := int(binary.LittleEndian.Uint16(extra[off+2 : off+4]))
			if classLenWords <= 0 {
				break
			}
			off += classLenWords * 4
		}
		devs[devID] = xiDevice{
			ID:      devID,
			Type:    devType,
			Name:    name,
			IsXTEST: strings.Contains(strings.ToUpper(name), "XTEST"),
		}
	}
	return devs, nil
}

func xiSelectRawEvents(conn net.Conn, majorOp byte, rootWin uint32) error {
	mask := uint32((1 << xiEvHierarchy) |
		(1 << xiEvRawKeyPress) |
		(1 << xiEvRawKeyRelease) |
		(1 << xiEvRawBtnPress) |
		(1 << xiEvRawBtnRelease) |
		(1 << xiEvRawMotion))
	var req [20]byte
	req[0] = majorOp
	req[1] = xiOpSelectEvents
	binary.LittleEndian.PutUint16(req[2:4], 5)
	binary.LittleEndian.PutUint32(req[4:8], rootWin)
	binary.LittleEndian.PutUint16(req[8:10], 1) // num_masks
	binary.LittleEndian.PutUint16(req[12:14], xiAllDevices)
	binary.LittleEndian.PutUint16(req[14:16], 1) // mask_len in 4-byte units
	binary.LittleEndian.PutUint32(req[16:20], mask)
	_, err := conn.Write(req[:])
	return err
}
