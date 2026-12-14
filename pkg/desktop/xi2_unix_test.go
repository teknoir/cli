//go:build unix

package desktop

import (
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestXI2MonitorGenericEventFramingAndAttribution(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = serverConn.Close() }()

	const xiMajorOp byte = 131
	const rootWin uint32 = 0x00000100

	// Mock X11 server speaking setup, QueryExtension, XIQueryVersion, XIQueryDevice, XISelectEvents.
	serverDone := make(chan error, 1)
	go func() {
		defer close(serverDone)
		// 1. Read X11 setup request (12 bytes header + padded auth).
		var setupHdr [12]byte
		if _, err := io.ReadFull(serverConn, setupHdr[:]); err != nil {
			serverDone <- err
			return
		}
		authNameLen := int(binary.LittleEndian.Uint16(setupHdr[6:8]))
		authDataLen := int(binary.LittleEndian.Uint16(setupHdr[8:10]))
		if pad := pad4(authNameLen) + pad4(authDataLen); pad > 0 {
			if _, err := io.ReadFull(serverConn, make([]byte, pad)); err != nil {
				serverDone <- err
				return
			}
		}
		// Send setup success with 0 formats, 0 vendor, 1 screen whose root == rootWin.
		body := make([]byte, 36)
		body[20] = 1 // numRoots
		binary.LittleEndian.PutUint32(body[32:36], rootWin)
		var respHdr [8]byte
		respHdr[0] = 1
		binary.LittleEndian.PutUint16(respHdr[6:8], uint16(len(body)/4))
		_, _ = serverConn.Write(append(respHdr[:], body...))

		// 2. QueryExtension("XInputExtension")
		var qhdr [8]byte
		if _, err := io.ReadFull(serverConn, qhdr[:]); err != nil {
			serverDone <- err
			return
		}
		qlen := int(binary.LittleEndian.Uint16(qhdr[2:4]))*4 - 8
		if _, err := io.ReadFull(serverConn, make([]byte, qlen)); err != nil {
			serverDone <- err
			return
		}
		var qrep [32]byte
		qrep[0] = 1
		qrep[8] = 1 // present
		qrep[9] = xiMajorOp
		_, _ = serverConn.Write(qrep[:])

		// 3. XIQueryVersion(2, 2)
		if _, err := io.ReadFull(serverConn, make([]byte, 8)); err != nil {
			serverDone <- err
			return
		}
		var vrep [32]byte
		vrep[0] = 1
		binary.LittleEndian.PutUint16(vrep[8:10], 2)
		binary.LittleEndian.PutUint16(vrep[10:12], 2)
		_, _ = serverConn.Write(vrep[:])

		// 4. XIQueryDevice(XIAllDevices)
		if _, err := io.ReadFull(serverConn, make([]byte, 8)); err != nil {
			serverDone <- err
			return
		}
		var devBuf []byte
		appendDev := func(id, typ uint16, name string) {
			b := make([]byte, 12+pad4(len(name)))
			binary.LittleEndian.PutUint16(b[0:2], id)
			binary.LittleEndian.PutUint16(b[2:4], typ)
			binary.LittleEndian.PutUint16(b[8:10], uint16(len(name)))
			b[10] = 1
			copy(b[12:], name)
			devBuf = append(devBuf, b...)
		}
		appendDev(2, xiMasterPointer, "Virtual core pointer")
		appendDev(4, xiSlavePointer, "Virtual core XTEST pointer")
		appendDev(6, xiSlavePointer, "TigerVNC pointer")

		var drep [32]byte
		drep[0] = 1
		binary.LittleEndian.PutUint32(drep[4:8], uint32(len(devBuf)/4))
		binary.LittleEndian.PutUint16(drep[8:10], 3)
		_, _ = serverConn.Write(append(drep[:], devBuf...))

		// 5. XISelectEvents (20 bytes)
		if _, err := io.ReadFull(serverConn, make([]byte, 20)); err != nil {
			serverDone <- err
			return
		}

		// Send GenericEvent type 35 with extra length=3 words (12 extra bytes!) from XTEST (id=4).
		// If the reader failed to consume those 12 extra bytes (the xgb bug), the next packet would desync.
		sendRaw := func(evType, devID, sourceID uint16, extraWords uint32) {
			pkt := make([]byte, 32+extraWords*4)
			pkt[0] = x11GenericEventTyp
			pkt[1] = xiMajorOp
			binary.LittleEndian.PutUint32(pkt[4:8], extraWords)
			binary.LittleEndian.PutUint16(pkt[8:10], evType)
			binary.LittleEndian.PutUint16(pkt[10:12], devID)
			binary.LittleEndian.PutUint16(pkt[20:22], sourceID)
			_, _ = serverConn.Write(pkt)
		}
		sendRaw(xiEvRawBtnPress, 4, 4, 3) // XTEST -> must be ignored
		sendRaw(xiEvRawMotion, 2, 2, 2)   // Master duplicate -> must be ignored
		sendRaw(xiEvRawMotion, 6, 6, 4)   // TigerVNC -> MUST trigger human event!
	}()

	mon, err := startXI2MonitorOnConn(clientConn, "MIT-MAGIC-COOKIE-1", make([]byte, 16))
	if err != nil {
		t.Fatalf("startXI2MonitorOnConn: %v", err)
	}
	defer func() { _ = mon.Close() }()

	select {
	case ts := <-mon.Events():
		if ts.IsZero() {
			t.Fatalf("expected non-zero timestamp")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("did not receive human input event from TigerVNC pointer")
	}

	// Ensure no spurious extra event arrived for the XTEST or Master events.
	select {
	case extra := <-mon.Events():
		t.Fatalf("unexpected extra event %v (XTEST or Master should be filtered)", extra)
	case <-time.After(100 * time.Millisecond):
	}

	// Alive() reports true while connected and transitions to false when the X server closes the connection.
	if !mon.Alive() {
		t.Fatal("expected mon.Alive() == true while connected")
	}
	_ = serverConn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for mon.Alive() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if mon.Alive() {
		t.Fatal("expected mon.Alive() == false after X server disconnect")
	}
}

func TestReadXAuthority(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "Xauthority")
	host, _ := os.Hostname()
	cookie := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

	var buf []byte
	putStr := func(s []byte) {
		var l [2]byte
		binary.BigEndian.PutUint16(l[:], uint16(len(s)))
		buf = append(buf, l[:]...)
		buf = append(buf, s...)
	}
	var fam [2]byte
	binary.BigEndian.PutUint16(fam[:], 256) // FamilyLocal
	buf = append(buf, fam[:]...)
	putStr([]byte(host))
	putStr([]byte("1"))
	putStr([]byte("MIT-MAGIC-COOKIE-1"))
	putStr(cookie)

	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatal(err)
	}
	name, data := readXAuthority(path, "1")
	if name != "MIT-MAGIC-COOKIE-1" || len(data) != 16 || data[0] != 1 || data[15] != 16 {
		t.Fatalf("readXAuthority got name=%q len=%d", name, len(data))
	}
	name2, data2 := readXAuthority(path, "2")
	if name2 != "" || len(data2) != 0 {
		t.Fatalf("wrong display matched: name=%q len=%d", name2, len(data2))
	}
}
