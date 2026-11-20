package gep9

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"testing"
)

func TestJamesBrownMMUAndFixedPage(t *testing.T) {
	b := NewBus()
	b.InitJamesBrown()

	// Default: MMUEN=1, TR=1, Task 1 slot 0 = 0x00, slot 7 = 0x3F (& 0x1F = 0x1F)
	b.WriteByte(0x0100, 0x42)
	if got := b.PhysRam[0x00100]; got != 0x42 {
		t.Fatalf("slot 0 expected phys 0x00100=0x42, got 0x%02X", got)
	}

	// Map Task 1 slot 2 ($4000..$5FFF) to block 0x15 (phys 0x2A000..0x2BFFF)
	b.WriteByte(0xFFAA, 0x15)
	b.WriteByte(0x4321, 0x99)
	if got := b.PhysRam[0x2A321]; got != 0x99 {
		t.Fatalf("slot 2 block 0x15 expected phys 0x2A321=0x99, got 0x%02X", got)
	}

	// Fixed $FE00..$FEFF always maps to block $3F (phys 0x3FE00..0x3FEFF) even if slot 7 is remapped
	b.WriteByte(0xFFAF, 0x03)
	b.WriteByte(0xFE55, 0xAB)
	if got := b.PhysRam[0x3FE55]; got != 0xAB {
		t.Fatalf("$FE55 expected phys 0x3FE55=0xAB, got 0x%02X", got)
	}
	if got := b.ReadByte(0xFE55); got != 0xAB {
		t.Fatalf("$FE55 readback expected 0xAB, got 0x%02X", got)
	}

	// Unclaimed $FFxx does not panic
	b.WriteByte(0xFF00, 0x12)
	b.WriteByte(0xFFD9, 0x00)
	if got := b.ReadByte(0xFF00); got != 0xFF {
		t.Fatalf("unclaimed $FF00 expected 0xFF, got 0x%02X", got)
	}
}

func TestJamesBrownDevicesAndTrack34Boot(t *testing.T) {
	b := NewBus()
	// Create a minimal synthetic disk with Track-34 'OS' kernel header at LSN 612
	disk := make([]byte, (612+18)*256)
	disk[612*256+0] = 'O'
	disk[612*256+1] = 'S'
	disk[612*256+2] = 0x12 // NOP at $2602
	b.Disks[0] = disk

	if err := b.BootJamesBrownFromDisk0(); err != nil {
		t.Fatalf("BootJamesBrownFromDisk0 failed: %v", err)
	}
	if rst := b.ReadWord(0xFFFE); rst != 0x2500 {
		t.Fatalf("reset vector expected 0x2500, got 0x%04X", rst)
	}
	if b.ReadByte(0x2600) != 'O' || b.ReadByte(0x2601) != 'S' || b.ReadByte(0x2602) != 0x12 {
		t.Fatalf("Track-34 kernel not loaded at $2600..$2602")
	}

	// Sparse EmuDsk read past EOF zero-fills instead of failing
	b.WriteByte(0xFF86, 0)    // drive 0
	b.WriteByte(0xFF80, 0)    // LSN hi
	b.WriteByte(0xFF81, 0x10) // LSN = 4096 (way past len(disk))
	b.WriteByte(0xFF82, 0x00)
	b.WriteByte(0xFF84, 0x10) // buf = $1000
	b.WriteByte(0xFF85, 0x00)
	b.WriteByte(0x1005, 0x77)
	b.WriteByte(0xFF83, 0x00) // DMA read
	if st := b.ReadByte(0xFF83); st != 0 {
		t.Fatalf("sparse EmuDsk read expected status 0, got %d", st)
	}
	if got := b.ReadByte(0x1005); got != 0x00 {
		t.Fatalf("sparse EmuDsk read expected zero-fill at $1005, got 0x%02X", got)
	}

	// Arrow key translation controlled by $FF42 bit 7
	b.WriteByte(0xFF42, 0x03) // bit 7 clear -> CoCo arrows
	b.EnqueueRawConsoleKey(128)
	if got := b.ReadByte(0xFF15); got != 0x0C {
		t.Fatalf("Up arrow (128) with $FF42=0x03 expected 0x0C, got 0x%02X", got)
	}
	b.WriteByte(0xFF42, 0x83) // bit 7 set -> raw tether arrows
	b.EnqueueRawConsoleKey(128)
	b.EnqueueRawConsoleKey(133)
	if got := b.ReadByte(0xFF15); got != 128 {
		t.Fatalf("Up arrow (128) with $FF42=0x83 expected 128, got %d", got)
	}
	if got := b.ReadByte(0xFF15); got != 133 {
		t.Fatalf("PgDn (133) with $FF42=0x83 expected 133, got %d", got)
	}

	// InfoPort ($FF43-$FF44)
	b.WriteByte(0xFF43, 0xA5)
	if b.ReadByte(0xFF43) != 0x01 {
		t.Fatalf("InfoPort expected ready=1 after writing 0xA5")
	}
	var info []byte
	for {
		ch := b.ReadByte(0xFF44)
		if ch == 0 {
			break
		}
		info = append(info, ch)
	}
	if !strings.Contains(string(info), "Board\tgep9 (--jamesbrown)") {
		t.Fatalf("unexpected InfoPort report: %q", string(info))
	}
}

func TestTetherWireCobsAndBeckerTunnel(t *testing.T) {
	pkt := []byte{TetherFoggyNet, 0x00, 0xE2, 0xFE, 0x00, 0xFF}
	enc := CobsEncode(pkt, true)
	if bytes.IndexByte(enc, 0x00) != -1 {
		t.Fatalf("CobsEncode produced 0x00 byte inside frame")
	}
	dec, err := CobsDecode(enc, true)
	if err != nil {
		t.Fatalf("CobsDecode error: %v", err)
	}
	if !bytes.Equal(dec, pkt) {
		t.Fatalf("roundtrip mismatch: got %x, want %x", dec, pkt)
	}
}

func TestTetherSessionBeckerTxStrictFIFO(t *testing.T) {
	b := NewBus()
	b.InitJamesBrown()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inW.Close()

	const totalBytes = 50000
	var got []byte
	readDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 4096)
		var cur []byte
		for {
			n, err := outR.Read(buf)
			if n > 0 {
				for _, ch := range buf[:n] {
					if ch == 0 {
						if len(cur) > 0 {
							pkt, decErr := CobsDecode(cur, true)
							if decErr != nil {
								_, _ = io.Copy(io.Discard, outR)
								readDone <- decErr
								return
							}
							if len(pkt) > 1 && pkt[0] == TetherFoggyNet {
								got = append(got, pkt[1:]...)
							}
							cur = cur[:0]
						}
					} else {
						cur = append(cur, ch)
					}
				}
			}
			if err != nil {
				if err == io.EOF {
					readDone <- nil
				} else {
					readDone <- err
				}
				return
			}
		}
	}()

	ts := StartTetherSession(inR, outW, b, true)

	stopFlusher := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopFlusher:
				return
			default:
				ts.FlushBeckerTx()
			}
		}
	}()

	for i := 0; i < totalBytes; i++ {
		b.WriteByte(0xFF46, byte(i*37+13))
		if i%263 == 262 {
			_ = b.ReadByte(0xFF45)
		}
	}
	close(stopFlusher)
	wg.Wait()
	ts.FlushBeckerTx()
	ts.Close()
	_ = outW.Close()

	if err := <-readDone; err != nil {
		t.Fatalf("reader error: %v", err)
	}
	if len(got) != totalBytes {
		t.Fatalf("got %d bytes, want %d", len(got), totalBytes)
	}
	for i := 0; i < totalBytes; i++ {
		want := byte(i*37 + 13)
		if got[i] != want {
			t.Fatalf("FIFO order mismatch at index %d: got 0x%02X, want 0x%02X", i, got[i], want)
		}
	}
}
