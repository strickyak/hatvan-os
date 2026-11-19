package gep9

import (
	"encoding/binary"
	"fmt"
	"time"
)

func (b *Bus) notifyWake() {
	if b.WakeChan != nil {
		select {
		case b.WakeChan <- struct{}{}:
		default:
		}
	}
}

// InitJamesBrown initializes the Bus for the tfr911h_jamesbrown hardware profile:
// 256 KB RAM, CoCo 3 GIME + DeepMmu, AudioSn76489, InfoPort, BeckerPort, EmuDsk, TermAcia, RtcPort, DeepVectors.
func (b *Bus) InitJamesBrown() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.Engine = EngineJamesBrown
	b.PhysRamMask = 0x3FFFF // 256 KB (32 x 8 KB blocks: 0x00..0x1F)
	b.Coco3GimeTimerEnabled = true
	b.GimeInit0 = 0x40 // MMUEN = 1
	b.GimeInit1 = 0x01 // TR = 1 (Task 1)
	b.MmuTask = 1
	b.GimeIrqEn = 0
	b.GimeIrqPending = 0
	b.GimeFirqEn = 0
	b.GimeFirqPending = 0
	b.JbVbordPending = false
	b.JbAudioCtrl = 0x03
	b.JbSn76489Writes = 0
	b.JbInfoBuf = nil
	b.JbInfoPos = 0
	b.JbBeckerRx = nil
	b.JbBeckerRxCount = 0
	b.JbBeckerTxCount = 0
	b.JbBeckerEmptyPolls = 0
	for i := 0; i < 16; i++ {
		b.JbGimeRegs[i] = 0
		b.JbPalette[i] = 0x12 // CoCo 3 default green
	}
	b.MmuRegs[0][0] = 0x00
	b.MmuRegs[1][0] = 0x00
	for i := 1; i < 8; i++ {
		b.MmuRegs[0][i] = byte(0x38 + i)
		b.MmuRegs[1][i] = byte(0x38 + i)
	}
}

// jbPhysAddr translates a 16-bit logical 6309 address (< $FF00) to an 18-bit physical RAM address (0..0x3FFFF),
// matching firmware/lib/mem/deep_mmu.h on TFR/911H (256 KB RAM, mask 0x1F).
func (b *Bus) jbPhysAddr(addr uint16) uint32 {
	if addr >= 0xFE00 {
		// Fixed CoCo 3 $FE00..$FEFF page maps to block $3F (& 0x1F = 0x1F -> base 0x3E000).
		return 0x3E000 | uint32(addr&0x1FFF)
	}
	slot := addr >> 13
	var blk byte
	if (b.GimeInit0 & 0x40) != 0 {
		blk = b.MmuRegs[b.MmuTask&1][slot] & 0x1F
	} else {
		blk = byte(0x38+slot) & 0x1F
	}
	return (uint32(blk) << 13) | uint32(addr&0x1FFF)
}

// BootJamesBrownFromDisk0 loads the Track-34 'OS' kernel (LSN 612..629, 18 sectors = 4608 bytes)
// from Drive 0 into logical $2600..$37FF and installs the CoCo 3 DOS launcher at $2500 + vectors at $FFF0..$FFFF,
// matching load_nitros9l2_common + install_coco3_dos_launcher in firmware/engines/deep65280.h.
func (b *Bus) BootJamesBrownFromDisk0() error {
	b.InitJamesBrown()

	b.mu.Lock()
	defer b.mu.Unlock()

	disk := b.Disks[0]
	if len(disk) == 0 {
		return fmt.Errorf("jamesbrown boot requires a disk image in drive 0 (-disk0)")
	}

	const bootLSN = 612
	const bootSectors = 18
	var bootBuf [bootSectors * 256]byte
	for s := 0; s < bootSectors; s++ {
		off := (bootLSN + s) * 256
		for i := 0; i < 256; i++ {
			if off+i < len(disk) {
				bootBuf[s*256+i] = disk[off+i]
			}
		}
	}
	if bootBuf[0] != 'O' || bootBuf[1] != 'S' {
		return fmt.Errorf("drive 0 Track-34 LSN %d missing 'OS' kernel signature (got 0x%02X 0x%02X)",
			bootLSN, bootBuf[0], bootBuf[1])
	}

	// Zero physical RAM and install CoCo 3 hardware interrupt vectors into JbVectorRam ($FFF0..$FFFF).
	for i := 0; i < 0x40000; i++ {
		b.PhysRam[i] = 0
	}
	coco3Vectors := [8]uint16{0x0000, 0xFEEE, 0xFEF1, 0xFEF4, 0xFEF7, 0xFEFA, 0xFEFD, 0x2500}
	for i, v := range coco3Vectors {
		binary.BigEndian.PutUint16(b.JbVectorRam[i*2:(i+1)*2], v)
	}

	// 9-byte CoCo DOS stub at $2500: orcc #$50 ; lds #$0500 ; jmp $2602
	stub := [9]byte{0x1A, 0x50, 0x10, 0xCE, 0x05, 0x00, 0x7E, 0x26, 0x02}
	for i, v := range stub {
		b.PhysRam[b.jbPhysAddr(0x2500+uint16(i))] = v
	}

	// Copy 18 Track-34 sectors into logical $2600..$37FF through MMU translation.
	for i, v := range bootBuf {
		b.PhysRam[b.jbPhysAddr(0x2600+uint16(i))] = v
	}

	return nil
}

// JamesBrownTick60Hz triggers the 60 Hz CoCo 3 GIME vertical border interrupt (VBORD, $FF92 bit 0x08).
func (b *Bus) JamesBrownTick60Hz() {
	b.mu.Lock()
	defer b.mu.Unlock()

	if (b.GimeInit0&0x20) != 0 && (b.GimeIrqEn&0x08) != 0 {
		b.JbVbordPending = true
		b.evalIRQ()
	} else {
		b.notifyWake()
	}
}

// EnqueueRawConsoleKey pushes a raw byte from tether into ConsoleIn without LF->CR mangling.
func (b *Bus) EnqueueRawConsoleKey(ch byte) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.ConsoleIn = append(b.ConsoleIn, ch)
	b.RegStat |= 0x02
	b.evalIRQ()
	b.notifyWake()
}

// EnqueueBeckerRx appends bytes from foggynet into the Becker RX FIFO ($FF45/$FF46).
func (b *Bus) EnqueueBeckerRx(data []byte) {
	if len(data) == 0 {
		return
	}
	b.mu.Lock()
	b.JbBeckerRx = append(b.JbBeckerRx, data...)
	b.JbBeckerRxCount += uint64(len(data))
	b.mu.Unlock()
	b.notifyWake()
}

// SetWallTime records local Unix seconds from tether's T_WALLTIME packet.
func (b *Bus) SetWallTime(localUnixSec uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.JbWallBaseUnix = int64(localUnixSec)
	b.JbWallSetMonoUnix = time.Now().Unix()
	b.JbWallSet = true
}

func (b *Bus) peekJbConsoleCharLocked() (byte, bool) {
	if len(b.ConsoleIn) == 0 && b.StdinChan != nil {
		b.pollStdinLocked()
	}
	rawArrows := (b.JbAudioCtrl & 0x80) != 0
	var cocoArrows = [4]byte{0x0C, 0x0A, 0x08, 0x09}
	for len(b.ConsoleIn) > 0 {
		ch := b.ConsoleIn[0]
		if ch >= 128 {
			if ch > 133 {
				b.ConsoleIn = b.ConsoleIn[1:]
				continue
			}
			if !rawArrows {
				if ch > 131 {
					b.ConsoleIn = b.ConsoleIn[1:]
					continue
				}
				return cocoArrows[ch-128], true
			}
		}
		return ch, true
	}
	return 0, false
}

func (b *Bus) readJbAciaStatus() byte {
	st := byte(0x02) // TDRE always ready
	_, hasChar := b.peekJbConsoleCharLocked()
	if hasChar {
		st |= 0x01 // RDRF
	}
	rxIrq := hasChar && (b.AciaCtrl&0x80) != 0
	txIrq := (b.AciaCtrl & 0x60) == 0x20
	if rxIrq || txIrq {
		st |= 0x80
	}
	return st
}

func (b *Bus) readJbAciaData() byte {
	ch, ok := b.peekJbConsoleCharLocked()
	if ok && len(b.ConsoleIn) > 0 {
		b.ConsoleIn = b.ConsoleIn[1:]
	}
	b.evalIRQ()
	return ch
}

func (b *Bus) formatJbInfoLocked() {
	disk0 := b.DiskPaths[0]
	if disk0 == "" && b.Disks[0] != nil {
		disk0 = "(memory)"
	}
	fujiMode := "none (standalone)"
	if b.TetherActive {
		fujiMode = "foggynet (tether COBS tunnel)"
	}
	report := fmt.Sprintf(
		"Board\tgep9 (--jamesbrown)\n"+
			"Engine\t%s\n"+
			"RAM\t256 KB\n"+
			"Disk0\t%s\n"+
			"FujiNet\t%s\n"+
			"BeckerTX\t%d\n"+
			"BeckerRX\t%d\n"+
			"AudioCtrl\t$%02X\n",
		string(b.Engine),
		disk0,
		fujiMode,
		b.JbBeckerTxCount,
		b.JbBeckerRxCount,
		b.JbAudioCtrl,
	)
	b.JbInfoBuf = append([]byte(report), 0)
	b.JbInfoPos = 0
}

func (b *Bus) readJbRtcReg(idx uint16) byte {
	var t time.Time
	if b.JbWallSet {
		elapsed := time.Now().Unix() - b.JbWallSetMonoUnix
		t = time.Unix(b.JbWallBaseUnix+elapsed, 0).UTC()
	} else {
		t = time.Now()
	}
	y := t.Year()
	switch idx & 7 {
	case 0:
		return byte(y / 100)
	case 1:
		return byte(y % 100)
	case 2:
		return byte(t.Month())
	case 3:
		return byte(t.Day())
	case 4:
		return byte(t.Weekday())
	case 5:
		return byte(t.Hour())
	case 6:
		return byte(t.Minute())
	case 7:
		return byte(t.Second())
	}
	return 0
}

func (b *Bus) readIOJamesBrown(addr uint16) byte {
	if addr >= 0xFFF0 {
		return b.JbVectorRam[addr-0xFFF0]
	}

	switch {
	case addr == 0xFF14: // TermAcia status
		return b.readJbAciaStatus()
	case addr == 0xFF15: // TermAcia RX data
		return b.readJbAciaData()

	case addr >= 0xFF20 && addr <= 0xFF23 && b.Coco6BitDacEnabled:
		return b.readPia1(addr)

	case addr == 0xFF41: // AudioSn76489 chip (write-only; reads 0 like firmware)
		return 0x00
	case addr == 0xFF42: // AudioSn76489 control
		return b.JbAudioCtrl

	case addr == 0xFF43: // InfoPort status
		if len(b.JbInfoBuf) > 0 && b.JbInfoPos < len(b.JbInfoBuf) {
			return 0x01
		}
		return 0x00
	case addr == 0xFF44: // InfoPort stream data
		if b.JbInfoPos < len(b.JbInfoBuf) {
			v := b.JbInfoBuf[b.JbInfoPos]
			b.JbInfoPos++
			return v
		}
		return 0x00

	case addr == 0xFF45: // BeckerPort status
		flushFn := b.JbOnBeckerFlush
		if flushFn != nil {
			b.mu.Unlock()
			flushFn()
			b.mu.Lock()
		}
		if len(b.JbBeckerRx) > 0 {
			b.JbBeckerEmptyPolls = 0
			return 0x02
		}
		b.JbBeckerEmptyPolls++
		if b.TetherActive && b.JbBeckerEmptyPolls >= 64 && b.WakeChan != nil {
			wc := b.WakeChan
			b.mu.Unlock()
			select {
			case <-wc:
			case <-time.After(200 * time.Microsecond):
			}
			b.mu.Lock()
			if len(b.JbBeckerRx) > 0 {
				b.JbBeckerEmptyPolls = 0
				return 0x02
			}
		}
		return 0x00

	case addr == 0xFF46: // BeckerPort RX data
		if len(b.JbBeckerRx) > 0 {
			v := b.JbBeckerRx[0]
			b.JbBeckerRx = b.JbBeckerRx[1:]
			return v
		}
		return 0xFF

	case addr >= 0xFF80 && addr <= 0xFF86: // EmuDsk
		return b.readEmuDsk(addr)

	case addr == 0xFF90: // Coco3Gime INIT0
		return b.GimeInit0
	case addr == 0xFF91: // Coco3Gime INIT1
		return b.GimeInit1
	case addr == 0xFF92: // Coco3Gime IRQENR (read returns pending & enabled, clears latch)
		var v byte
		if (b.GimeInit0 & 0x20) != 0 {
			if (b.GimeIrqEn&0x08) != 0 && b.JbVbordPending {
				v |= 0x08
			}
			if (b.GimeIrqEn&0x20) != 0 && (b.GimeIrqPending&0x20) != 0 {
				v |= 0x20
			}
		}
		b.JbVbordPending = false
		b.GimeIrqPending = 0
		b.evalIRQ()
		return v
	case addr == 0xFF93: // Coco3Gime FIRQENR
		v := b.GimeFirqEn
		if (b.GimeInit0 & 0x10) != 0 {
			v = b.GimeFirqPending & b.GimeFirqEn
		}
		b.GimeFirqPending = 0
		b.evalFIRQ()
		return v
	case addr == 0xFF94:
		return b.GimeTimerMSB
	case addr == 0xFF95:
		return b.GimeTimerLSB
	case addr >= 0xFF96 && addr <= 0xFF9F:
		return b.JbGimeRegs[addr-0xFF90]

	case addr >= 0xFFA0 && addr <= 0xFFA7:
		return b.MmuRegs[0][addr-0xFFA0]
	case addr >= 0xFFA8 && addr <= 0xFFAF:
		return b.MmuRegs[1][addr-0xFFA8]

	case addr >= 0xFFB0 && addr <= 0xFFBF:
		return b.JbPalette[addr-0xFFB0]

	case addr >= 0xFFC0 && addr <= 0xFFC7:
		return b.readJbRtcReg(addr - 0xFFC0)

	default:
		// Unclaimed $FF00..$FFEF (PIA0, PIA1, SAM, etc.) returns 0xFF on TFR/911H without panicking.
		return 0xFF
	}
}

func (b *Bus) writeIOJamesBrown(addr uint16, val byte) {
	if addr >= 0xFFF0 {
		b.JbVectorRam[addr-0xFFF0] = val
		return
	}

	switch {
	case addr == 0xFF14: // TermAcia control
		b.writeAciaCtrl(val)
	case addr == 0xFF15: // TermAcia TX data
		b.writeAciaData(val)

	case addr >= 0xFF20 && addr <= 0xFF23 && b.Coco6BitDacEnabled:
		b.writePia1(addr, val)

	case addr == 0xFF41: // AudioSn76489 chip write
		b.JbSn76489Writes++
	case addr == 0xFF42: // AudioSn76489 control
		b.JbAudioCtrl = val
		b.evalIRQ()

	case addr == 0xFF43: // InfoPort trigger
		if val == 0xA5 {
			b.formatJbInfoLocked()
		}
	case addr == 0xFF44: // InfoPort data (read-only)

	case addr == 0xFF45: // BeckerPort status (read-only)
	case addr == 0xFF46: // BeckerPort TX data
		b.JbBeckerTxCount++
		b.JbBeckerEmptyPolls = 0
		txFn := b.JbOnBeckerTx
		if txFn != nil {
			b.mu.Unlock()
			txFn(val)
			b.mu.Lock()
		}

	case addr >= 0xFF80 && addr <= 0xFF86: // EmuDsk
		b.writeEmuDsk(addr, val)

	case addr == 0xFF90: // Coco3Gime INIT0
		b.GimeInit0 = val
		b.evalIRQ()
		b.evalFIRQ()
	case addr == 0xFF91: // Coco3Gime INIT1
		b.GimeInit1 = val
		b.MmuTask = val & 0x01
	case addr == 0xFF92: // Coco3Gime IRQENR
		b.GimeIrqEn = val & 0x3F
		if (val & 0x08) == 0 {
			b.JbVbordPending = false
		}
		b.evalIRQ()
	case addr == 0xFF93: // Coco3Gime FIRQENR
		b.GimeFirqEn = val & 0x3F
		b.evalFIRQ()
	case addr == 0xFF94:
		b.GimeTimerMSB = val & 0x0F
		b.JbGimeRegs[4] = val & 0x0F
		b.GimeTimerReload = (uint16(b.GimeTimerMSB) << 8) | uint16(b.GimeTimerLSB)
		b.GimeTimerCycleAccum = 0
	case addr == 0xFF95:
		b.GimeTimerLSB = val
		b.JbGimeRegs[5] = val
		b.GimeTimerReload = (uint16(b.GimeTimerMSB) << 8) | uint16(b.GimeTimerLSB)
		b.GimeTimerCycleAccum = 0
	case addr >= 0xFF96 && addr <= 0xFF9F:
		b.JbGimeRegs[addr-0xFF90] = val

	case addr >= 0xFFA0 && addr <= 0xFFA7:
		b.MmuRegs[0][addr-0xFFA0] = val
	case addr >= 0xFFA8 && addr <= 0xFFAF:
		b.MmuRegs[1][addr-0xFFA8] = val

	case addr >= 0xFFB0 && addr <= 0xFFBF:
		c := val & 0x3F
		b.JbPalette[addr-0xFFB0] = c
		b.PhysRam[addr] = c

	case addr >= 0xFFC0 && addr <= 0xFFC7:
		// RtcPort registers are read-only

	default:
		// Unclaimed $FF00..$FFEF writes ignored cleanly.
	}
}
