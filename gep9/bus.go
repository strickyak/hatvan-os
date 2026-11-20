package gep9

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

type EngineType string

const (
	EngineHatvan           EngineType = "hatvan"
	EngineFlat65280v2      EngineType = "flat65280v2"
	EngineDeep65280v2      EngineType = "deep65280v2"
	EngineMulticomp09Fuzix EngineType = "multicomp09fuzix"
	EngineJamesBrown       EngineType = "jamesbrown"
)

var (
	ErrUserAccessTrap = errors.New("user process attempted access to protected page $FF00..$FFFF")
	ErrKernelIOPanic  = errors.New("kernel accessed unmapped port in page $FF00..$FFFF")
	ErrFlatStrayRead  = errors.New("flat65280v2: stray read in $FF00..$FFEE")
	ErrFlatStrayWrite = errors.New("flat65280v2: stray write in $FF00..$FFFF")
	ErrFlatClockCrash = errors.New("flat65280v2: crash and core dump requested via CLOCK_AND_STOP ($FE)")
	ErrDeepStrayRead  = errors.New("deep65280v2: stray read in $FF00..$FFFF")
	ErrDeepStrayWrite = errors.New("deep65280v2: stray write in $FF00..$FFFF")
)

// Bus manages memory across all 256 tasks, page protection, and I/O devices.
type Bus struct {
	mu sync.Mutex

	Engine EngineType

	// Memory[task][65536]
	Memory [256][65536]byte

	CurrentTask uint8

	// Turbo9Sim I/O registers ($FF00..$FF03)
	RegStat byte // $FF02: Bit 0 = Timer.Ready, Bit 1 = Term.RxReady
	RegCtrl byte // $FF03: Bit 0 = Ctrl.TimrIRQ, Bit 1 = Ctrl.TermIRQ

	// Console streams
	ConsoleIn   []byte
	ConsoleOut  io.Writer
	LogOut      io.Writer
	StdinChan   <-chan byte
	CurlyEscape bool
	lastTermCR  bool

	// Hatvan Disk I/O ($FF10..$FF1B)
	DiskDrive      byte      // $FF10: Drive unit selector (0..3)
	DiskStatus     byte      // $FF11: Disk.CmdSt (0=busy, 1=OKAY, >1=error)
	DiskSector     uint32    // $FF14..$FF17: 32-bit LSN (Big-Endian)
	DiskTargetTask byte      // $FF18: Target task
	DiskTargetAddr uint32    // $FF19..$FF1B: 24-bit task memory address (Big-Endian)
	Disks          [4][]byte // Up to 4 disk images
	DiskFiles      [4]*os.File
	DiskPaths      [4]string

	// Hatvan TaskFuse ($FF20)
	TaskFuseArmed  bool
	TaskFuseTarget uint8

	// CoCo PIA1 & 6-bit DAC ($FF20..$FF23)
	Coco6BitDacEnabled bool
	Dac6BitSample      byte
	Pia1DataA          byte
	Pia1DdrA           byte
	Pia1Cra            byte
	Pia1DataB          byte
	Pia1DdrB           byte
	Pia1Crb            byte

	// CoCo 3 GIME Programmable Timer ($FF90..$FF95)
	Coco3GimeTimerEnabled bool
	GimeInit0             byte
	GimeInit1             byte
	GimeIrqEn             byte
	GimeIrqPending        byte
	GimeFirqEn            byte
	GimeFirqPending       byte
	GimeTimerMSB          byte
	GimeTimerLSB          byte
	GimeTimerReload       uint16
	GimeTimerCycleAccum   uint64

	// Hatvan DMA Copy ($FF21..$FF2F)
	DmaStatus  byte   // $FF21: DMA.CmdSt (0=busy, 1=OKAY, >1=error)
	DmaSrcTask byte   // $FF24: Source task
	DmaSrcAddr uint32 // $FF25..$FF27: 24-bit source address (Big-Endian)
	DmaDstTask byte   // $FF28: Destination task
	DmaDstAddr uint32 // $FF29..$FF2B: 24-bit destination address (Big-Endian)
	DmaCount   uint32 // $FF2C..$FF2F: 32-bit transfer count (Big-Endian)

	// Hatvan Shared Curtain ($FF30..$FF33)
	SharedMemoryCurtain uint32 // $FF30..$FF33 (32-bit, default 0x0000E000)

	// Hatvan Task Security ($FF34..$FF36)
	TaskFlagsTarget byte // $FF34: target task to configure (default: 1)
	TaskFlags       [256]byte

	// EMBIGGEN 8KB page mapping ($FF40..$FF47)
	Embiggen       bool
	EmbiggenMMap   [256][8]byte
	EmbiggenBlocks [256][256]*[8192]byte

	// flat65280v2 EMUDSK registers ($FF80..$FF86)
	EmuDskLSN      uint32 // $FF80..$FF82: 24-bit LSN
	EmuDskStatus   byte   // $FF83: Command / Status
	EmuDskBuffer   uint16 // $FF84..$FF85: 16-bit RAM buffer pointer
	EmuDskDrive    byte   // $FF86: Drive unit selection (0..3)
	EmuDskFifoBuf  [256]byte
	EmuDskFifoIdx  uint8
	EmuDskFifoMode bool

	// flat65280v2 CLOCK_AND_STOP register ($FF87)
	ClockAndStop byte // $FF87: Bit 0 = Tick, Bit 1 = IRQ En, Bits 4..5 = Rate, $FC=exit(0), $FD=exit(1), $FE=crash

	// flat65280v2 ACIA M6850 registers ($FF88..$FF89)
	AciaCtrl byte // $FF88: Control register (Write)

	// deep65280v2 physical RAM (up to 2MB) and MMU
	PhysRam     [2097152]byte // Up to 256 8KB blocks (pages 0..255)
	PhysRamMask uint32        // 0x1FFFF (128K), 0x7FFFF (512K), or 0x1FFFFF (2M)
	MmuRegs     [2][8]byte    // Task 0 and Task 1 DAT registers ($FFA0..$FFAF)
	MmuTask     byte          // Active MMU Task (bit 0: $FF91)

	// multicomp09fuzix MMU ($FFDE..$FFDF)
	McMap0 [8]byte // Task / Map 0 mapping (8 x 8KB blocks)
	McMap1 [8]byte // Kernel / Map 1 mapping (8 x 8KB blocks)
	McSlot byte    // Selected slot index (0..15)
	McTR   byte    // Active map: 0 = Map 0, 1 = Map 1

	// multicomp09fuzix SPI SD controller ($FFD8..$FFDC)
	McSdLba0 byte // $FFDA: LBA[7:0]
	McSdLba1 byte // $FFDB: LBA[15:8]
	McSdLba2 byte // $FFDC: LBA[23:16]
	McSdCtl  byte // $FFD9: Status/Command (0x80 idle, 0xE0 read, 0xA0 write)
	McSdBuf  [512]byte
	McSdIdx  int

	// multicomp09fuzix 50Hz Timer ($FFDD)
	McTimerEn      bool // bit 1: Timer enable
	McTimerPending bool // bit 7: Interrupt pending

	// jamesbrown (tfr911h_jamesbrown) devices & tunnel state
	JbVectorRam        [16]byte
	JbGimeRegs         [16]byte
	JbPalette          [16]byte
	JbVbordPending     bool
	JbAudioCtrl        byte // $FF42: bit 0 click, bit 1 bell, bit 7 raw tether arrows
	JbSn76489Writes    uint64
	JbInfoBuf          []byte
	JbInfoPos          int
	JbBeckerRx         []byte
	JbBeckerRxCount    uint64
	JbBeckerTxCount    uint64
	JbBeckerEmptyPolls int
	JbOnBeckerTx       func(b byte)
	JbOnBeckerFlush    func()
	JbWallBaseUnix     int64
	JbWallSetMonoUnix  int64
	JbWallSet          bool
	TetherActive       bool
	WakeChan           chan struct{}

	// Callback when IRQ / FIRQ line state changes
	OnIRQChanged  func(asserted bool)
	OnFIRQChanged func(asserted bool)

	// Exit / Halt ($FF05, $FF87)
	ExitCode int
	OnHalt   func(exitCode int)
	OnCrash  func()

	// Callback when memory write cycle occurs (for tracing)
	OnWrite func(addr uint16, val byte)
}

// NewBus constructs an initialized Bus with all memory zeroed.
func NewBus() *Bus {
	curtain := uint32(0x0000E000)
	if s := os.Getenv("HATVAN_SHARED_CURTAIN"); s != "" {
		if v, err := strconv.ParseUint(strings.TrimPrefix(s, "0x"), 16, 32); err == nil {
			curtain = uint32(v)
		}
	}
	b := &Bus{
		Engine:              EngineHatvan,
		CurrentTask:         0,
		TaskFlagsTarget:     1,
		SharedMemoryCurtain: curtain,
		PhysRamMask:         0x7FFFF, // 512KB default
		ConsoleOut:          os.Stdout,
		LogOut:              os.Stderr,
		Pia1Cra:             0x04,
	}
	if os.Getenv("HATVAN_EMBIGGEN") == "1" || strings.ToLower(os.Getenv("HATVAN_EMBIGGEN")) == "true" {
		b.Embiggen = true
	}
	for t := 0; t < 256; t++ {
		for s := 0; s < 8; s++ {
			b.EmbiggenMMap[t][s] = byte(s)
		}
	}
	for i := 0; i < 8; i++ {
		b.MmuRegs[0][i] = byte(0x38 + i)
		b.MmuRegs[1][i] = byte(0x38 + i)
	}
	for s := 0; s < 8; s++ {
		b.McMap0[s] = byte(s)
		b.McMap1[s] = byte(s)
	}
	b.McSdCtl = 0x80
	b.JbAudioCtrl = 0x03
	b.WakeChan = make(chan struct{}, 1)
	return b
}

func (b *Bus) embiggenBytePtr(task uint8, block uint8, offset uint16) *byte {
	if block < 8 {
		return &b.Memory[task][uint16(block)*8192+offset]
	}
	blk := b.EmbiggenBlocks[task][block]
	if blk == nil {
		blk = new([8192]byte)
		b.EmbiggenBlocks[task][block] = blk
	}
	return &blk[offset]
}

// SetRamSize configures the physical RAM size for deep65280v2.
func (b *Bus) SetRamSize(bytes int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch bytes {
	case 128 * 1024:
		b.PhysRamMask = 0x1FFFF
	case 256 * 1024:
		b.PhysRamMask = 0x3FFFF
	case 512 * 1024:
		b.PhysRamMask = 0x7FFFF
	case 2048 * 1024:
		b.PhysRamMask = 0x1FFFFF
	default:
		return fmt.Errorf("unsupported RAM size: %d bytes (supported: 128k, 256k, 512k, 2m)", bytes)
	}
	return nil
}

// deepPhysAddr maps a 16-bit address to a 21-bit physical RAM address for deep65280v2.
// It handles the locked $FExx page, MMU translation, and physical RAM mask mirroring.
func (b *Bus) deepPhysAddr(addr uint16) uint32 {
	if addr >= 0xFE00 {
		return (0x70000 + uint32(addr)) & b.PhysRamMask
	}
	slot := addr >> 13
	page := b.MmuRegs[b.MmuTask&1][slot]
	return ((uint32(page) << 13) | uint32(addr&0x1FFF)) & b.PhysRamMask
}

// ReadByte reads an 8-bit value from the current task's memory space.
func (b *Bus) ReadByte(addr uint16) byte {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.Engine == EngineJamesBrown {
		if addr >= 0xFF00 {
			return b.readIOJamesBrown(addr)
		}
		return b.PhysRam[b.jbPhysAddr(addr)]
	}

	if b.Engine == EngineMulticomp09Fuzix {
		if addr >= 0xFFD0 && addr <= 0xFFDF {
			return b.readIOMulticomp(addr)
		}
		return b.PhysRam[b.mcPhysAddr(addr)]
	}

	if b.Engine == EngineDeep65280v2 {
		if addr >= 0xFF00 {
			return b.readIODeep(addr)
		}
		return b.PhysRam[b.deepPhysAddr(addr)]
	}

	if b.Engine == EngineFlat65280v2 {
		if addr >= 0xFF00 {
			return b.readIOFlat(addr)
		}
		return b.Memory[0][addr]
	}

	// EMBIGGEN MMAP Vector at $FF40..$FF47 (accessible to all tasks without trap)
	if b.Embiggen && addr >= 0xFF40 && addr <= 0xFF47 {
		return b.EmbiggenMMap[b.CurrentTask][addr-0xFF40]
	}

	// In user tasks (Task > 0), access to $FF00..$FFFF is strictly forbidden unless blessed with I/O flag
	if addr >= 0xFF00 {
		if b.CurrentTask == 0 || (b.TaskFlags[b.CurrentTask]&0x01) != 0 {
			return b.readIO(addr)
		}
		panic(fmt.Errorf("%w: read at 0x%04X in task %d", ErrUserAccessTrap, addr, b.CurrentTask))
	}

	// Shared Memory Curtain for Tasks 0, 1, and 2
	curtain := uint16(b.SharedMemoryCurtain & 0xFFFF)
	if curtain > 0 && addr >= curtain && b.CurrentTask <= 2 {
		if !b.Embiggen || b.EmbiggenMMap[b.CurrentTask][addr>>13] == byte(addr>>13) {
			return b.Memory[0][addr]
		}
	}

	if b.Embiggen {
		slot := addr >> 13
		offset := addr & 0x1FFF
		block := b.EmbiggenMMap[b.CurrentTask][slot]
		return *b.embiggenBytePtr(b.CurrentTask, block, offset)
	}

	return b.Memory[b.CurrentTask][addr]
}

// WriteByte writes an 8-bit value to the current task's memory space.
func (b *Bus) WriteByte(addr uint16, val byte) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.OnWrite != nil {
		b.OnWrite(addr, val)
	}

	if b.Engine == EngineJamesBrown {
		if addr >= 0xFF00 {
			b.writeIOJamesBrown(addr, val)
			return
		}
		b.PhysRam[b.jbPhysAddr(addr)] = val
		return
	}

	if b.Engine == EngineMulticomp09Fuzix {
		if addr >= 0xFFD0 && addr <= 0xFFDF {
			b.writeIOMulticomp(addr, val)
			return
		}
		b.PhysRam[b.mcPhysAddr(addr)] = val
		return
	}

	if b.Engine == EngineDeep65280v2 {
		if addr >= 0xFF00 {
			b.writeIODeep(addr, val)
			return
		}
		b.PhysRam[b.deepPhysAddr(addr)] = val
		return
	}

	if b.Engine == EngineFlat65280v2 {
		if addr >= 0xFF00 {
			b.writeIOFlat(addr, val)
			return
		}
		b.Memory[0][addr] = val
		return
	}

	// EMBIGGEN MMAP Vector at $FF40..$FF47 (accessible to all tasks without trap)
	if b.Embiggen && addr >= 0xFF40 && addr <= 0xFF47 {
		b.EmbiggenMMap[b.CurrentTask][addr-0xFF40] = val
		return
	}

	// In user tasks (Task > 0), access to $FF00..$FFFF is strictly forbidden unless blessed with I/O flag
	if addr >= 0xFF00 {
		if b.CurrentTask == 0 || (b.TaskFlags[b.CurrentTask]&0x01) != 0 {
			b.writeIO(addr, val)
			return
		}
		panic(fmt.Errorf("%w: write at 0x%04X in task %d", ErrUserAccessTrap, addr, b.CurrentTask))
	}

	// Shared Memory Curtain for Tasks 0, 1, and 2
	curtain := uint16(b.SharedMemoryCurtain & 0xFFFF)
	if curtain > 0 && addr >= curtain && b.CurrentTask <= 2 {
		if !b.Embiggen || b.EmbiggenMMap[b.CurrentTask][addr>>13] == byte(addr>>13) {
			b.Memory[0][addr] = val
			return
		}
	}

	if b.Embiggen {
		slot := addr >> 13
		offset := addr & 0x1FFF
		block := b.EmbiggenMMap[b.CurrentTask][slot]
		*b.embiggenBytePtr(b.CurrentTask, block, offset) = val
		return
	}

	b.Memory[b.CurrentTask][addr] = val
}

// ReadWord reads a big-endian 16-bit word.
func (b *Bus) ReadWord(addr uint16) uint16 {
	hi := uint16(b.ReadByte(addr))
	lo := uint16(b.ReadByte(addr + 1))
	return (hi << 8) | lo
}

// WriteWord writes a big-endian 16-bit word.
func (b *Bus) WriteWord(addr uint16, val uint16) {
	b.WriteByte(addr, byte(val>>8))
	b.WriteByte(addr+1, byte(val))
}

func (b *Bus) readIO(addr uint16) byte {
	// Vectors $FFF0..$FFFF are stored in Task 0 RAM
	if addr >= 0xFFF0 {
		return b.Memory[0][addr]
	}

	switch addr {
	case 0xFF00: // Term.Out
		return 0

	case 0xFF01: // Term.In
		if len(b.ConsoleIn) == 0 && b.StdinChan != nil {
			b.pollStdinLocked()
		}
		if len(b.ConsoleIn) > 0 {
			ch := b.ConsoleIn[0]
			b.ConsoleIn = b.ConsoleIn[1:]
			if len(b.ConsoleIn) == 0 {
				b.RegStat &^= 0x02 // Clear Term.RxReady
			} else {
				b.RegStat |= 0x02
			}
			b.evalIRQ()
			return ch
		}
		if b.StdinChan == nil {
			return 0x04
		}
		return 0 // Non-blocking: returns 0 if no character ready

	case 0xFF02: // Reg.Stat
		if len(b.ConsoleIn) == 0 && b.StdinChan != nil {
			b.pollStdinLocked()
		}
		return b.RegStat

	case 0xFF03: // Reg.Ctrl
		return b.RegCtrl

	case 0xFF04: // logchar
		return 0

	case 0xFF05: // exit code
		return byte(b.ExitCode)

	case 0xFF10:
		return b.DiskDrive
	case 0xFF11:
		st := b.DiskStatus
		b.DiskStatus = 0 // Reset on read
		return st
	case 0xFF12, 0xFF13:
		return 0
	case 0xFF14:
		return byte(b.DiskSector >> 24)
	case 0xFF15:
		return byte(b.DiskSector >> 16)
	case 0xFF16:
		return byte(b.DiskSector >> 8)
	case 0xFF17:
		return byte(b.DiskSector)
	case 0xFF18:
		return b.DiskTargetTask
	case 0xFF19:
		return byte(b.DiskTargetAddr >> 16)
	case 0xFF1A:
		return byte(b.DiskTargetAddr >> 8)
	case 0xFF1B:
		return byte(b.DiskTargetAddr)

	case 0xFF20:
		if b.TaskFuseArmed {
			return b.TaskFuseTarget
		}
		return b.CurrentTask

	case 0xFF21:
		st := b.DmaStatus
		b.DmaStatus = 0 // Reset on read
		return st
	case 0xFF22, 0xFF23:
		return 0
	case 0xFF24:
		return b.DmaSrcTask
	case 0xFF25:
		return byte(b.DmaSrcAddr >> 16)
	case 0xFF26:
		return byte(b.DmaSrcAddr >> 8)
	case 0xFF27:
		return byte(b.DmaSrcAddr)
	case 0xFF28:
		return b.DmaDstTask
	case 0xFF29:
		return byte(b.DmaDstAddr >> 16)
	case 0xFF2A:
		return byte(b.DmaDstAddr >> 8)
	case 0xFF2B:
		return byte(b.DmaDstAddr)
	case 0xFF2C:
		return byte(b.DmaCount >> 24)
	case 0xFF2D:
		return byte(b.DmaCount >> 16)
	case 0xFF2E:
		return byte(b.DmaCount >> 8)
	case 0xFF2F:
		return byte(b.DmaCount)

	case 0xFF30:
		return byte(b.SharedMemoryCurtain >> 24)
	case 0xFF31:
		return byte(b.SharedMemoryCurtain >> 16)
	case 0xFF32:
		return byte(b.SharedMemoryCurtain >> 8)
	case 0xFF33:
		return byte(b.SharedMemoryCurtain)

	case 0xFF34:
		return b.TaskFlagsTarget
	case 0xFF35: // TaskFlagsRegister
		return b.TaskFlags[b.TaskFlagsTarget]

	case 0xFF36: // PurgeTaskMem
		return 0

	case 0xFF40, 0xFF41, 0xFF42, 0xFF43, 0xFF44, 0xFF45, 0xFF46, 0xFF47:
		if b.Embiggen {
			return b.EmbiggenMMap[b.CurrentTask][addr-0xFF40]
		}
		panic(fmt.Errorf("%w: read at unmapped 0x%04X in Task 0", ErrKernelIOPanic, addr))

	default:
		panic(fmt.Errorf("%w: read at unmapped 0x%04X in Task 0", ErrKernelIOPanic, addr))
	}
}

func (b *Bus) writeIO(addr uint16, val byte) {
	// Vectors $FFF0..$FFFF can be configured in Task 0 RAM
	if addr >= 0xFFF0 {
		b.Memory[0][addr] = val
		return
	}

	switch addr {
	case 0xFF00: // Term.Out (putchar)
		if b.ConsoleOut != nil {
			if val == 10 && b.lastTermCR {
				b.lastTermCR = false
			} else if val == 10 || val == 13 {
				b.lastTermCR = (val == 13)
				b.ConsoleOut.Write([]byte{'\n'})
			} else {
				b.lastTermCR = false
				if b.CurlyEscape && !(val >= 32 && val <= 126) {
					fmt.Fprintf(b.ConsoleOut, "{%d}", val)
				} else {
					b.ConsoleOut.Write([]byte{val})
				}
			}
		}

	case 0xFF01: // Term.In (read only)
		// Ignored on write

	case 0xFF02: // Reg.Stat: writing a 1 clears corresponding flag
		b.RegStat &^= (val & 0x03)
		if len(b.ConsoleIn) > 0 {
			b.RegStat |= 0x02
		}
		b.evalIRQ()

	case 0xFF03: // Reg.Ctrl: update control bits
		b.RegCtrl = val & 0x03
		b.evalIRQ()

	case 0xFF04: // logchar
		if b.LogOut != nil {
			b.LogOut.Write([]byte{val})
		}

	case 0xFF05: // exit code
		b.ExitCode = int(val)
		if b.OnHalt != nil {
			b.OnHalt(int(val))
		}

	case 0xFF10:
		b.DiskDrive = val & 0x03
	case 0xFF11: // Disk.CmdSt: 1=Read, 2=Write
		b.executeDiskCommand(val)
	case 0xFF12, 0xFF13:
		// Reserved
	case 0xFF14:
		b.DiskSector = (b.DiskSector & 0x00FFFFFF) | (uint32(val) << 24)
	case 0xFF15:
		b.DiskSector = (b.DiskSector & 0xFF00FFFF) | (uint32(val) << 16)
	case 0xFF16:
		b.DiskSector = (b.DiskSector & 0xFFFF00FF) | (uint32(val) << 8)
	case 0xFF17:
		b.DiskSector = (b.DiskSector & 0xFFFFFF00) | uint32(val)
	case 0xFF18:
		b.DiskTargetTask = val
	case 0xFF19:
		b.DiskTargetAddr = (b.DiskTargetAddr & 0x00FFFF) | (uint32(val) << 16)
	case 0xFF1A:
		b.DiskTargetAddr = (b.DiskTargetAddr & 0xFF00FF) | (uint32(val) << 8)
	case 0xFF1B:
		b.DiskTargetAddr = (b.DiskTargetAddr & 0xFFFF00) | uint32(val)

	case 0xFF20: // TaskFuse
		b.TaskFuseArmed = true
		b.TaskFuseTarget = val

	case 0xFF21: // DMA.CmdSt
		if val == 1 {
			b.executeDMACopy()
		}
	case 0xFF22, 0xFF23:
		// Reserved
	case 0xFF24:
		b.DmaSrcTask = val
	case 0xFF25:
		b.DmaSrcAddr = (b.DmaSrcAddr & 0x00FFFF) | (uint32(val) << 16)
	case 0xFF26:
		b.DmaSrcAddr = (b.DmaSrcAddr & 0xFF00FF) | (uint32(val) << 8)
	case 0xFF27:
		b.DmaSrcAddr = (b.DmaSrcAddr & 0xFFFF00) | uint32(val)
	case 0xFF28:
		b.DmaDstTask = val
	case 0xFF29:
		b.DmaDstAddr = (b.DmaDstAddr & 0x00FFFF) | (uint32(val) << 16)
	case 0xFF2A:
		b.DmaDstAddr = (b.DmaDstAddr & 0xFF00FF) | (uint32(val) << 8)
	case 0xFF2B:
		b.DmaDstAddr = (b.DmaDstAddr & 0xFFFF00) | uint32(val)
	case 0xFF2C:
		b.DmaCount = (b.DmaCount & 0x00FFFFFF) | (uint32(val) << 24)
	case 0xFF2D:
		b.DmaCount = (b.DmaCount & 0xFF00FFFF) | (uint32(val) << 16)
	case 0xFF2E:
		b.DmaCount = (b.DmaCount & 0xFFFF00FF) | (uint32(val) << 8)
	case 0xFF2F:
		b.DmaCount = (b.DmaCount & 0xFFFFFF00) | uint32(val)

	case 0xFF30:
		b.SharedMemoryCurtain = (b.SharedMemoryCurtain & 0x00FFFFFF) | (uint32(val) << 24)
	case 0xFF31:
		b.SharedMemoryCurtain = (b.SharedMemoryCurtain & 0xFF00FFFF) | (uint32(val) << 16)
	case 0xFF32:
		b.SharedMemoryCurtain = (b.SharedMemoryCurtain & 0xFFFF00FF) | (uint32(val) << 8)
	case 0xFF33:
		b.SharedMemoryCurtain = (b.SharedMemoryCurtain & 0xFFFFFF00) | uint32(val)

	case 0xFF34: // TaskFlagsTarget: target task to configure
		b.TaskFlagsTarget = val
	case 0xFF35: // TaskFlagsRegister: sets flags for TaskFlagsTarget (Bit 0 = allow I/O)
		b.TaskFlags[b.TaskFlagsTarget] = val

	case 0xFF36: // PurgeTaskMem: zero task memory if val != 0
		if val != 0 {
			b.purgeTaskMem(val)
		}

	case 0xFF40, 0xFF41, 0xFF42, 0xFF43, 0xFF44, 0xFF45, 0xFF46, 0xFF47:
		if b.Embiggen {
			b.EmbiggenMMap[b.CurrentTask][addr-0xFF40] = val
			return
		}
		panic(fmt.Errorf("%w: write at unmapped 0x%04X in Task 0", ErrKernelIOPanic, addr))

	default:
		panic(fmt.Errorf("%w: write at unmapped 0x%04X in Task 0", ErrKernelIOPanic, addr))
	}
}

func (b *Bus) evalIRQ() {
	var asserted bool
	if b.Engine == EngineJamesBrown {
		rdrf := len(b.ConsoleIn) > 0
		rxIrq := rdrf && (b.AciaCtrl&0x80) != 0
		txIrq := (b.AciaCtrl & 0x60) == 0x20
		aciaIRQ := rxIrq || txIrq
		ien := (b.GimeInit0 & 0x20) != 0
		vbordIRQ := ien && (b.GimeIrqEn&0x08) != 0 && b.JbVbordPending
		tmrIRQ := ien && (b.GimeIrqEn&0x20) != 0 && (b.GimeIrqPending&0x20) != 0
		asserted = aciaIRQ || vbordIRQ || tmrIRQ
	} else if b.Engine == EngineMulticomp09Fuzix {
		asserted = b.McTimerPending
	} else if b.Engine == EngineFlat65280v2 || b.Engine == EngineDeep65280v2 {
		rdrf := len(b.ConsoleIn) > 0
		rie := (b.AciaCtrl & 0x80) != 0
		aciaIRQ := rdrf && rie
		clockIRQ := (b.ClockAndStop&0x01 != 0) && (b.ClockAndStop&0x02 != 0)
		gimeIRQ := b.Coco3GimeTimerEnabled && (b.GimeIrqPending&b.GimeIrqEn) != 0
		asserted = aciaIRQ || clockIRQ || gimeIRQ
	} else {
		asserted = (b.RegStat & b.RegCtrl & 0x03) != 0
	}
	if asserted {
		b.notifyWake()
	}
	if b.OnIRQChanged != nil {
		b.OnIRQChanged(asserted)
	}
}

func (b *Bus) evalFIRQ() {
	var asserted bool
	if b.Engine == EngineJamesBrown {
		fen := (b.GimeInit0 & 0x10) != 0
		asserted = fen && (b.GimeFirqPending&b.GimeFirqEn) != 0
	} else {
		asserted = (b.Engine == EngineFlat65280v2 || b.Engine == EngineDeep65280v2) &&
			b.Coco3GimeTimerEnabled && (b.GimeFirqPending&b.GimeFirqEn) != 0
	}
	if asserted {
		b.notifyWake()
	}
	if b.OnFIRQChanged != nil {
		b.OnFIRQChanged(asserted)
	}
}

func (b *Bus) readPia1(addr uint16) byte {
	switch addr {
	case 0xFF20:
		if (b.Pia1Cra & 0x04) == 0 {
			return b.Pia1DdrA
		}
		return b.Pia1DataA & b.Pia1DdrA
	case 0xFF21:
		return b.Pia1Cra
	case 0xFF22:
		if (b.Pia1Crb & 0x04) == 0 {
			return b.Pia1DdrB
		}
		return b.Pia1DataB & b.Pia1DdrB
	case 0xFF23:
		return b.Pia1Crb
	}
	return 0
}

func (b *Bus) writePia1(addr uint16, val byte) {
	switch addr {
	case 0xFF20:
		if (b.Pia1Cra & 0x04) == 0 {
			b.Pia1DdrA = val
		} else {
			b.Pia1DataA = val
			b.Dac6BitSample = ((val & b.Pia1DdrA) >> 2) & 0x3F
		}
	case 0xFF21:
		b.Pia1Cra = val
	case 0xFF22:
		if (b.Pia1Crb & 0x04) == 0 {
			b.Pia1DdrB = val
		} else {
			b.Pia1DataB = val
		}
	case 0xFF23:
		b.Pia1Crb = val
	}
}

func (b *Bus) readGimeTimer(addr uint16) byte {
	switch addr {
	case 0xFF90:
		return b.GimeInit0
	case 0xFF91:
		return b.GimeInit1
	case 0xFF92:
		v := b.GimeIrqPending & b.GimeIrqEn
		b.GimeIrqPending = 0
		b.evalIRQ()
		return v
	case 0xFF93:
		v := b.GimeFirqPending & b.GimeFirqEn
		b.GimeFirqPending = 0
		b.evalFIRQ()
		return v
	case 0xFF94:
		return b.GimeTimerMSB
	case 0xFF95:
		return b.GimeTimerLSB
	}
	return 0
}

func (b *Bus) writeGimeTimer(addr uint16, val byte) {
	switch addr {
	case 0xFF90:
		b.GimeInit0 = val
	case 0xFF91:
		b.GimeInit1 = val
		b.MmuTask = val & 0x01
	case 0xFF92:
		b.GimeIrqEn = val & 0x3F
		b.evalIRQ()
	case 0xFF93:
		b.GimeFirqEn = val & 0x3F
		b.evalFIRQ()
	case 0xFF94:
		b.GimeTimerMSB = val & 0x0F
		b.GimeTimerReload = (uint16(b.GimeTimerMSB) << 8) | uint16(b.GimeTimerLSB)
		b.GimeTimerCycleAccum = 0
	case 0xFF95:
		b.GimeTimerLSB = val
		b.GimeTimerReload = (uint16(b.GimeTimerMSB) << 8) | uint16(b.GimeTimerLSB)
		b.GimeTimerCycleAccum = 0
	}
}

// AdvanceGimeTimer advances the CoCo 3 GIME programmable timer by cpuCycles (at 2*0.89 MHz CPU rate).
func (b *Bus) AdvanceGimeTimer(cpuCycles uint64) {
	if !b.Coco3GimeTimerEnabled {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	reload := uint64(b.GimeTimerReload)
	if reload == 0 {
		return
	}
	// At 2*0.89 MHz CPU clock, each 0.89 MHz timer count is 2 CPU cycles.
	periodCycles := reload * 2
	b.GimeTimerCycleAccum += cpuCycles
	if b.GimeTimerCycleAccum >= periodCycles {
		b.GimeTimerCycleAccum %= periodCycles
		b.GimeIrqPending |= 0x20
		b.GimeFirqPending |= 0x20
		b.evalIRQ()
		b.evalFIRQ()
	}
}

// McTimerTick signals a 50Hz periodic timer tick for multicomp09fuzix.
func (b *Bus) McTimerTick() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.McTimerEn {
		b.McTimerPending = true
		b.evalIRQ()
	}
}

// TimerTick signals a 60Hz timer tick.
func (b *Bus) TimerTick() {
	if b.Engine == EngineJamesBrown {
		b.JamesBrownTick60Hz()
		return
	}
	if b.Engine == EngineFlat65280v2 || b.Engine == EngineDeep65280v2 || b.Engine == EngineMulticomp09Fuzix {
		return // Handled via ClockTick or McTimerTick
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	b.RegStat |= 0x01 // Timer.Ready
	b.evalIRQ()
}

func (b *Bus) readIOFlat(addr uint16) byte {
	if addr >= 0xFFF0 {
		return b.Memory[0][addr]
	}

	switch {
	case addr >= 0xFF20 && addr <= 0xFF23 && b.Coco6BitDacEnabled:
		return b.readPia1(addr)
	case addr >= 0xFF90 && addr <= 0xFF95 && b.Coco3GimeTimerEnabled:
		return b.readGimeTimer(addr)
	case addr >= 0xFF80 && addr <= 0xFF86:
		return b.readEmuDsk(addr)
	case addr == 0xFF87:
		return b.readClockAndStop()
	case addr == 0xFF88:
		return b.readAciaStatus()
	case addr == 0xFF89:
		return b.readAciaData()
	default:
		panic(fmt.Errorf("%w: read at 0x%04X", ErrFlatStrayRead, addr))
	}
}

func (b *Bus) writeIOFlat(addr uint16, val byte) {
	switch {
	case addr >= 0xFF20 && addr <= 0xFF23 && b.Coco6BitDacEnabled:
		b.writePia1(addr, val)
	case addr >= 0xFF90 && addr <= 0xFF95 && b.Coco3GimeTimerEnabled:
		b.writeGimeTimer(addr, val)
	case addr >= 0xFF80 && addr <= 0xFF86:
		b.writeEmuDsk(addr, val)
	case addr == 0xFF87:
		b.writeClockAndStop(val)
	case addr == 0xFF88:
		b.writeAciaCtrl(val)
	case addr == 0xFF89:
		b.writeAciaData(val)
	default:
		panic(fmt.Errorf("%w: write at 0x%04X", ErrFlatStrayWrite, addr))
	}
}

func (b *Bus) readIODeep(addr uint16) byte {
	if addr >= 0xFFF0 {
		return b.PhysRam[b.deepPhysAddr(addr)]
	}

	switch {
	case addr >= 0xFF80 && addr <= 0xFF86:
		return b.readEmuDsk(addr)
	case addr == 0xFF87:
		return b.readClockAndStop()
	case addr == 0xFF88:
		return b.readAciaStatus()
	case addr == 0xFF89:
		return b.readAciaData()
	case addr >= 0xFF00 && addr <= 0xFF03:
		return 0 // PIA0 dummy
	case addr >= 0xFF20 && addr <= 0xFF23 && b.Coco6BitDacEnabled:
		return b.readPia1(addr)
	case addr >= 0xFF90 && addr <= 0xFF95 && b.Coco3GimeTimerEnabled:
		return b.readGimeTimer(addr)
	case addr == 0xFF90:
		return 0 // GIME Init0
	case addr == 0xFF92 || addr == 0xFF93:
		return 0 // GIME IrqEnR / Status
	case addr == 0xFF91:
		return b.MmuTask
	case addr >= 0xFFA0 && addr <= 0xFFA7:
		return b.MmuRegs[0][addr-0xFFA0]
	case addr >= 0xFFA8 && addr <= 0xFFAF:
		return b.MmuRegs[1][addr-0xFFA8]
	case addr == 0xFFD8 || addr == 0xFFDE:
		return 0 // SAM speed / mode
	default:
		panic(fmt.Errorf("%w: read at 0x%04X", ErrDeepStrayRead, addr))
	}
}

func (b *Bus) writeIODeep(addr uint16, val byte) {
	if addr >= 0xFFF0 {
		b.PhysRam[b.deepPhysAddr(addr)] = val
		return
	}

	switch {
	case addr >= 0xFF00 && addr <= 0xFF03:
		// PIA0 dummy - ignored
	case addr >= 0xFF20 && addr <= 0xFF23 && b.Coco6BitDacEnabled:
		b.writePia1(addr, val)
	case addr >= 0xFF90 && addr <= 0xFF95 && b.Coco3GimeTimerEnabled:
		b.writeGimeTimer(addr, val)
	case addr >= 0xFF80 && addr <= 0xFF86:
		b.writeEmuDsk(addr, val)
	case addr == 0xFF87:
		b.writeClockAndStop(val)
	case addr == 0xFF88:
		b.writeAciaCtrl(val)
	case addr == 0xFF89:
		b.writeAciaData(val)
	case addr == 0xFF90:
		// GIME Init0 - ignored in deep65280v2
	case addr == 0xFF91:
		b.MmuTask = val & 0x01
	case addr == 0xFF92 || addr == 0xFF93:
		// GIME IrqEnR / Status - ignored
	case addr >= 0xFFA0 && addr <= 0xFFA7:
		b.MmuRegs[0][addr-0xFFA0] = val
	case addr >= 0xFFA8 && addr <= 0xFFAF:
		b.MmuRegs[1][addr-0xFFA8] = val
	case addr == 0xFFD8 || addr == 0xFFDE:
		// SAM speed / mode - ignored
	default:
		panic(fmt.Errorf("%w: write at 0x%04X", ErrDeepStrayWrite, addr))
	}
}

func (b *Bus) mcPhysAddr(addr uint16) uint32 {
	slot := addr >> 13
	var page byte
	if b.McTR != 0 {
		page = b.McMap1[slot]
	} else {
		page = b.McMap0[slot]
	}
	return ((uint32(page) << 13) | uint32(addr&0x1FFF)) & b.PhysRamMask
}

func (b *Bus) readIOMulticomp(addr uint16) byte {
	switch addr {
	case 0xFFD0: // UART0 Status
		return b.readAciaStatus()
	case 0xFFD1: // UART0 Data
		return b.readAciaData()
	case 0xFFD2: // UART1 Status
		return 0x02
	case 0xFFD3: // UART1 Data
		return 0
	case 0xFFD4: // UART2 Status (DriveWire)
		return 0x02
	case 0xFFD5: // UART2 Data
		return 0

	case 0xFFD8: // SDDATA
		return b.readMcSdData()
	case 0xFFD9: // SDCTL
		return b.McSdCtl
	case 0xFFDA: // SDLBA0
		return b.McSdLba0
	case 0xFFDB: // SDLBA1
		return b.McSdLba1
	case 0xFFDC: // SDLBA2
		return b.McSdLba2

	case 0xFFDD: // TIMER
		var val byte
		if b.McTimerPending {
			val |= 0x80
		}
		if b.McTimerEn {
			val |= 0x02
		}
		b.McTimerPending = false
		b.evalIRQ()
		return val

	case 0xFFDE: // MMUADR
		return (b.McTR << 6) | (b.McSlot & 0x0F) | 0x80 | 0x20
	case 0xFFDF: // MMUDAT
		if b.McSlot < 8 {
			return b.McMap0[b.McSlot]
		}
		return b.McMap1[b.McSlot-8]
	}
	return 0xFF
}

func (b *Bus) writeIOMulticomp(addr uint16, val byte) {
	switch addr {
	case 0xFFD0: // UART0 Control
		b.writeAciaCtrl(val)
	case 0xFFD1: // UART0 Data
		b.writeAciaData(val)
	case 0xFFD2, 0xFFD4:
		// ignore
	case 0xFFD3, 0xFFD5:
		// ignore

	case 0xFFD8: // SDDATA
		b.writeMcSdData(val)
	case 0xFFD9: // SDCTL
		b.writeMcSdCtl(val)
	case 0xFFDA: // SDLBA0
		b.McSdLba0 = val
	case 0xFFDB: // SDLBA1
		b.McSdLba1 = val
	case 0xFFDC: // SDLBA2
		b.McSdLba2 = val

	case 0xFFDD: // TIMER
		b.McTimerEn = (val & 0x02) != 0
		b.McTimerPending = false
		b.evalIRQ()

	case 0xFFDE: // MMUADR
		b.McSlot = val & 0x0F
		b.McTR = (val >> 6) & 1

	case 0xFFDF: // MMUDAT
		page := val
		if b.McSlot < 8 {
			b.McMap0[b.McSlot] = page
		} else {
			b.McMap1[b.McSlot-8] = page
		}
	}
}

func (b *Bus) writeMcSdCtl(cmd byte) {
	lba := uint32(b.McSdLba0) | (uint32(b.McSdLba1) << 8) | (uint32(b.McSdLba2) << 16)
	offset := int64(lba) * 512

	switch cmd {
	case 0x00: // SD_RD_CMD
		b.McSdIdx = 0
		disk := b.Disks[0]
		if disk != nil && offset+512 <= int64(len(disk)) {
			copy(b.McSdBuf[:], disk[offset:offset+512])
		} else {
			for i := range b.McSdBuf {
				b.McSdBuf[i] = 0
			}
		}
		b.McSdCtl = 0xE0 // Data byte ready

	case 0x01: // SD_WR_CMD
		b.McSdIdx = 0
		b.McSdCtl = 0xA0 // Ready for write data

	default:
		b.McSdCtl = 0x80 // Idle
	}
}

func (b *Bus) readMcSdData() byte {
	if b.McSdCtl != 0xE0 {
		return 0xFF
	}
	val := b.McSdBuf[b.McSdIdx]
	b.McSdIdx++
	if b.McSdIdx >= 512 {
		b.McSdIdx = 0
		b.McSdCtl = 0x80
	}
	return val
}

func (b *Bus) writeMcSdData(val byte) {
	if b.McSdCtl != 0xA0 {
		return
	}
	b.McSdBuf[b.McSdIdx] = val
	b.McSdIdx++
	if b.McSdIdx >= 512 {
		b.McSdIdx = 0
		b.McSdCtl = 0x80
		lba := uint32(b.McSdLba0) | (uint32(b.McSdLba1) << 8) | (uint32(b.McSdLba2) << 16)
		offset := int64(lba) * 512
		disk := b.Disks[0]
		if disk != nil && offset+512 <= int64(len(disk)) {
			copy(disk[offset:offset+512], b.McSdBuf[:])
		}
	}
}

func (b *Bus) readEmuDsk(addr uint16) byte {
	switch addr {
	case 0xFF80:
		return byte(b.EmuDskLSN >> 16)
	case 0xFF81:
		return byte(b.EmuDskLSN >> 8)
	case 0xFF82:
		return byte(b.EmuDskLSN)
	case 0xFF83:
		return b.EmuDskStatus
	case 0xFF84:
		if b.EmuDskFifoMode {
			val := b.EmuDskFifoBuf[b.EmuDskFifoIdx]
			b.EmuDskFifoIdx++
			return val
		}
		return byte(b.EmuDskBuffer >> 8)
	case 0xFF85:
		return byte(b.EmuDskBuffer)
	case 0xFF86:
		return b.EmuDskDrive
	default:
		return 0
	}
}

func (b *Bus) writeEmuDsk(addr uint16, val byte) {
	switch addr {
	case 0xFF80:
		b.EmuDskLSN = (b.EmuDskLSN & 0x00FFFF) | (uint32(val) << 16)
	case 0xFF81:
		b.EmuDskLSN = (b.EmuDskLSN & 0xFF00FF) | (uint32(val) << 8)
	case 0xFF82:
		b.EmuDskLSN = (b.EmuDskLSN & 0xFFFF00) | uint32(val)
	case 0xFF83:
		b.executeEmuDskCommand(val)
	case 0xFF84:
		b.EmuDskBuffer = (b.EmuDskBuffer & 0x00FF) | (uint16(val) << 8)
	case 0xFF85:
		b.EmuDskBuffer = (b.EmuDskBuffer & 0xFF00) | uint16(val)
		if b.EmuDskFifoMode {
			b.EmuDskFifoBuf[b.EmuDskFifoIdx] = val
			b.EmuDskFifoIdx++
		}
	case 0xFF86:
		b.EmuDskDrive = val
	}
}

func (b *Bus) executeEmuDskCommand(cmd byte) {
	if cmd == 0x02 { // Close / park (fast no-op even if drive unmounted)
		b.EmuDskStatus = 0
		return
	}
	if cmd == 0x11 { // Reset write FIFO
		b.EmuDskFifoMode = true
		b.EmuDskFifoIdx = 0
		b.EmuDskStatus = 0
		return
	}

	drv := int(b.EmuDskDrive)
	if drv < 0 || drv >= len(b.Disks) || b.Disks[drv] == nil {
		b.EmuDskStatus = 2 // Drive not enabled / not ready
		return
	}
	disk := b.Disks[drv]
	offset := int(b.EmuDskLSN) * 256
	sparse := b.Engine == EngineJamesBrown || cmd == 0x10 || cmd == 0x12

	if !sparse && offset+256 > len(disk) {
		b.EmuDskStatus = 6 // Seek / range error
		return
	}

	bufAddr := b.EmuDskBuffer

	switch cmd {
	case 0: // DMA Read Sector
		b.EmuDskFifoMode = false
		for i := 0; i < 256; i++ {
			targetAddr := bufAddr + uint16(i)
			if targetAddr >= 0xFF00 {
				b.EmuDskStatus = 6 // Buffer cannot cross into I/O page
				return
			}
			var v byte
			if offset+i < len(disk) {
				v = disk[offset+i]
			}
			if b.Engine == EngineJamesBrown {
				b.PhysRam[b.jbPhysAddr(targetAddr)] = v
			} else if b.Engine == EngineDeep65280v2 {
				b.PhysRam[b.deepPhysAddr(targetAddr)] = v
			} else {
				b.Memory[0][targetAddr] = v
			}
		}
		b.EmuDskStatus = 0

	case 1: // DMA Write Sector
		b.EmuDskFifoMode = false
		var sec [256]byte
		for i := 0; i < 256; i++ {
			srcAddr := bufAddr + uint16(i)
			if srcAddr >= 0xFF00 {
				b.EmuDskStatus = 6
				return
			}
			if b.Engine == EngineJamesBrown {
				sec[i] = b.PhysRam[b.jbPhysAddr(srcAddr)]
			} else if b.Engine == EngineDeep65280v2 {
				sec[i] = b.PhysRam[b.deepPhysAddr(srcAddr)]
			} else {
				sec[i] = b.Memory[0][srcAddr]
			}
		}
		b.commitDiskSectorWrite(drv, offset, sec[:])
		b.EmuDskStatus = 0

	case 0x10: // FIFO Read Sector
		b.EmuDskFifoMode = true
		b.EmuDskFifoIdx = 0
		for i := 0; i < 256; i++ {
			if offset+i < len(disk) {
				b.EmuDskFifoBuf[i] = disk[offset+i]
			} else {
				b.EmuDskFifoBuf[i] = 0
			}
		}
		b.EmuDskStatus = 0

	case 0x12: // FIFO Commit Write Sector
		b.EmuDskFifoMode = true
		b.EmuDskFifoIdx = 0
		b.commitDiskSectorWrite(drv, offset, b.EmuDskFifoBuf[:])
		b.EmuDskStatus = 0

	default:
		b.EmuDskStatus = 254 // Invalid command
	}
}

func (b *Bus) commitDiskSectorWrite(drv int, offset int, sec []byte) {
	if offset+256 > len(b.Disks[drv]) {
		grown := make([]byte, offset+256)
		copy(grown, b.Disks[drv])
		b.Disks[drv] = grown
	}
	copy(b.Disks[drv][offset:offset+256], sec)
	if drv >= 0 && drv < len(b.DiskFiles) && b.DiskFiles[drv] != nil {
		_, _ = b.DiskFiles[drv].WriteAt(sec, int64(offset))
	}
}

func (b *Bus) readAciaStatus() byte {
	st := byte(0x02) // Bit 1 = TDRE (always 1)
	if len(b.ConsoleIn) == 0 && b.StdinChan != nil {
		b.pollStdinLocked()
	}
	if len(b.ConsoleIn) > 0 {
		st |= 0x01 // Bit 0 = RDRF
	}
	if (st&0x01) != 0 && (b.AciaCtrl&0x80) != 0 {
		st |= 0x80 // Bit 7 = IRQ flag
	}
	return st
}

func (b *Bus) readAciaData() byte {
	if len(b.ConsoleIn) == 0 && b.StdinChan != nil {
		b.pollStdinLocked()
	}
	var ch byte
	if len(b.ConsoleIn) > 0 {
		ch = b.ConsoleIn[0]
		b.ConsoleIn = b.ConsoleIn[1:]
	}
	b.evalIRQ()
	return ch
}

func (b *Bus) writeAciaCtrl(val byte) {
	if (val & 0x03) == 0x03 {
		// Master Reset: clears internal registers, disables interrupts
		b.AciaCtrl = 0
	} else {
		b.AciaCtrl = val
	}
	b.evalIRQ()
}

func (b *Bus) writeAciaData(val byte) {
	if b.ConsoleOut != nil {
		if b.Engine == EngineMulticomp09Fuzix || b.Engine == EngineJamesBrown {
			b.ConsoleOut.Write([]byte{val})
		} else if val == 10 || val == 13 {
			b.ConsoleOut.Write([]byte{'\n'})
		} else if b.CurlyEscape && !(val >= 32 && val <= 126) {
			fmt.Fprintf(b.ConsoleOut, "{%d}", val)
		} else {
			b.ConsoleOut.Write([]byte{val})
		}
	}
}

func (b *Bus) readClockAndStop() byte {
	return b.ClockAndStop
}

func (b *Bus) printStopExplanation(msg string) {
	if b.ConsoleOut != nil {
		fmt.Fprint(b.ConsoleOut, msg)
		if f, ok := b.ConsoleOut.(interface{ Sync() error }); ok {
			_ = f.Sync()
		}
		if f, ok := b.ConsoleOut.(interface{ Flush() error }); ok {
			_ = f.Flush()
		}
	}
	if b.LogOut != nil && b.LogOut != b.ConsoleOut {
		fmt.Fprint(b.LogOut, msg)
		if f, ok := b.LogOut.(interface{ Sync() error }); ok {
			_ = f.Sync()
		}
		if f, ok := b.LogOut.(interface{ Flush() error }); ok {
			_ = f.Flush()
		}
	}
	_ = os.Stdout.Sync()
	_ = os.Stderr.Sync()
}

func (b *Bus) writeClockAndStop(val byte) {
	switch val {
	case 0xFC:
		b.printStopExplanation("\n *** Exiting with status 0 due to CLOCK_AND_STOP command $FC.\n")
		b.ExitCode = 0
		if b.OnHalt != nil {
			b.OnHalt(0)
		} else {
			os.Exit(0)
		}
		return
	case 0xFD:
		b.printStopExplanation("\n *** Exiting with status 1 due to CLOCK_AND_STOP command $FD.\n")
		b.ExitCode = 1
		if b.OnHalt != nil {
			b.OnHalt(1)
		} else {
			os.Exit(1)
		}
		return
	case 0xFE:
		b.printStopExplanation("\n *** Crashing due to CLOCK_AND_STOP command $FE.\n")
		if b.OnCrash != nil {
			b.OnCrash()
			return
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGABRT)
		panic(ErrFlatClockCrash)
	}

	newLow := b.ClockAndStop & 0x01
	if (val & 0x01) != 0 {
		newLow = 0
	}
	b.ClockAndStop = (val & 0xFE) | newLow
	b.evalIRQ()
}

// ClockTick signals a clock tick for the flat65280v2 engine.
func (b *Bus) ClockTick() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.ClockAndStop |= 0x01
	b.evalIRQ()
}

// ClockRateHz returns the configured clock rate in Hz for flat65280v2.
func (b *Bus) ClockRateHz() float64 {
	switch b.ClockAndStop & 0x30 {
	case 0x00:
		return 60.0
	case 0x10:
		return 50.0
	case 0x20:
		return 6.0
	case 0x30:
		return 0.1
	default:
		return 60.0
	}
}

// ClockCyclesPerTick returns the number of CPU cycles per clock tick given cpuHz.
func (b *Bus) ClockCyclesPerTick(cpuHz int) uint64 {
	if cpuHz <= 0 {
		return 0
	}
	switch b.ClockAndStop & 0x30 {
	case 0x00:
		return uint64(cpuHz / 60)
	case 0x10:
		return uint64(cpuHz / 50)
	case 0x20:
		return uint64(cpuHz / 6)
	case 0x30:
		return uint64(cpuHz) * 10
	default:
		return uint64(cpuHz / 60)
	}
}

// EnqueueKey simulates a user typing a key.
func (b *Bus) EnqueueKey(ch byte) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if ch == '\n' {
		ch = '\r'
	}
	b.ConsoleIn = append(b.ConsoleIn, ch)
	b.RegStat |= 0x02 // Term.RxReady
	b.evalIRQ()
}

// EnqueueString enqueues characters into ConsoleIn, translating '\n' to '\r' (OS-9 carriage return).
func (b *Bus) EnqueueString(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\n' {
			ch = '\r'
		}
		b.ConsoleIn = append(b.ConsoleIn, ch)
	}
	if len(b.ConsoleIn) > 0 {
		b.RegStat |= 0x02 // Term.RxReady
		b.evalIRQ()
	}
}

// ConsoleInEmpty returns true if ConsoleIn has no pending characters.
func (b *Bus) ConsoleInEmpty() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.ConsoleIn) == 0
}

// PollStdin non-blockingly drains available characters from StdinChan into ConsoleIn.
func (b *Bus) PollStdin() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pollStdinLocked()
}

func (b *Bus) pollStdinLocked() {
	if b.StdinChan == nil {
		return
	}
	added := false
	for {
		select {
		case ch, ok := <-b.StdinChan:
			if !ok {
				b.StdinChan = nil
				b.ConsoleIn = append(b.ConsoleIn, 0x04)
				b.RegStat |= 0x02
				b.evalIRQ()
				return
			}
			if ch == '\n' {
				ch = '\r'
			}
			b.ConsoleIn = append(b.ConsoleIn, ch)
			added = true
		default:
			if added || len(b.ConsoleIn) > 0 {
				b.RegStat |= 0x02 // Term.RxReady
				b.evalIRQ()
			}
			return
		}
	}
}

// LoadRawImage zeroes Task 0 memory and loads a 64KB raw image directly into Task 0.
// For deep65280v2, it also zeroes PhysRam, resets MMU registers, copies the 64KB image
// to physical pages $38..$3F (0x70000..0x7FFFF), and copies Slot 0 to physical page $00 (0x00000..0x01FFF).
// Slot 0 MMU register ($FFA0/$FFA8) is initialized to block $00, matching the legacy Level 2 SysBlock requirement.
func (b *Bus) LoadRawImage(data []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	for i := range b.Memory[0] {
		b.Memory[0][i] = 0
	}
	copy(b.Memory[0][:], data)

	for i := range b.PhysRam {
		b.PhysRam[i] = 0
	}
	destStart := 0x70000 & b.PhysRamMask
	copy(b.PhysRam[destStart:], data)
	if len(data) >= 0x2000 {
		copy(b.PhysRam[0x00000:], data[:0x2000])
	}
	// In 128K (16 blocks), physical block 8 (0x10000..0x11FFF, page $38) is user RAM, ensure it remains clean.
	if b.PhysRamMask == 0x1FFFF {
		for i := 0x10000; i < 0x12000 && i < len(b.PhysRam); i++ {
			b.PhysRam[i] = 0
		}
	}
	b.MmuTask = 0
	b.MmuRegs[0][0] = 0x00
	b.MmuRegs[1][0] = 0x00
	for i := 1; i < 8; i++ {
		b.MmuRegs[0][i] = byte(0x38 + i)
		b.MmuRegs[1][i] = byte(0x38 + i)
	}
	for s := 0; s < 8; s++ {
		b.EmbiggenMMap[0][s] = byte(s)
	}
	for blk := 0; blk < 256; blk++ {
		b.EmbiggenBlocks[0][blk] = nil
	}

	return nil
}


func (b *Bus) executeDiskCommand(cmd byte) {
	drv := int(b.DiskDrive)
	if drv >= len(b.Disks) || b.Disks[drv] == nil {
		b.DiskStatus = 2 // Error: drive not ready
		return
	}
	disk := b.Disks[drv]
	offset := int(b.DiskSector) * 256
	if offset+256 > len(disk) {
		b.DiskStatus = 3 // Error: sector out of range
		return
	}

	task := b.DiskTargetTask
	addr := b.DiskTargetAddr

	switch cmd {
	case 1: // Read sector from disk into memory
		for i := uint32(0); i < 256; i++ {
			b.writeTaskPhysByte24(task, addr+i, disk[offset+int(i)])
		}
		b.DiskStatus = 1 // OKAY

	case 2: // Write sector from memory to disk
		for i := uint32(0); i < 256; i++ {
			disk[offset+int(i)] = b.readTaskPhysByte24(task, addr+i)
		}
		b.DiskStatus = 1 // OKAY

	default:
		b.DiskStatus = 4 // Error: unknown command
	}
}

func (b *Bus) readTaskByte(task byte, addr uint16) byte {
	if b.Embiggen && addr >= 0xFF40 && addr <= 0xFF47 {
		return b.EmbiggenMMap[task][addr-0xFF40]
	}
	if addr >= 0xFF00 {
		if addr >= 0xFFF0 && task == 0 {
			return b.Memory[0][addr]
		}
		return 0
	}
	curtain := uint16(b.SharedMemoryCurtain & 0xFFFF)
	if curtain > 0 && addr >= curtain && task <= 2 {
		if !b.Embiggen || b.EmbiggenMMap[task][addr>>13] == byte(addr>>13) {
			return b.Memory[0][addr]
		}
	}
	if b.Embiggen {
		slot := addr >> 13
		offset := addr & 0x1FFF
		block := b.EmbiggenMMap[task][slot]
		return *b.embiggenBytePtr(task, block, offset)
	}
	return b.Memory[task][addr]
}

func (b *Bus) writeTaskByte(task byte, addr uint16, val byte) {
	if b.Embiggen && addr >= 0xFF40 && addr <= 0xFF47 {
		b.EmbiggenMMap[task][addr-0xFF40] = val
		return
	}
	if addr >= 0xFF00 {
		if addr >= 0xFFF0 && task == 0 {
			b.Memory[0][addr] = val
		}
		return
	}
	curtain := uint16(b.SharedMemoryCurtain & 0xFFFF)
	if curtain > 0 && addr >= curtain && task <= 2 {
		if !b.Embiggen || b.EmbiggenMMap[task][addr>>13] == byte(addr>>13) {
			b.Memory[0][addr] = val
			return
		}
	}
	if b.Embiggen {
		slot := addr >> 13
		offset := addr & 0x1FFF
		block := b.EmbiggenMMap[task][slot]
		*b.embiggenBytePtr(task, block, offset) = val
		return
	}
	b.Memory[task][addr] = val
}

func (b *Bus) readTaskPhysByte24(task byte, addr24 uint32) byte {
	if b.Embiggen && (addr24>>16) > 0 {
		block := uint8(addr24 / 8192)
		offset := uint16(addr24 % 8192)
		return *b.embiggenBytePtr(task, block, offset)
	}
	return b.readTaskByte(task, uint16(addr24))
}

func (b *Bus) writeTaskPhysByte24(task byte, addr24 uint32, val byte) {
	if b.Embiggen && (addr24>>16) > 0 {
		block := uint8(addr24 / 8192)
		offset := uint16(addr24 % 8192)
		*b.embiggenBytePtr(task, block, offset) = val
		return
	}
	b.writeTaskByte(task, uint16(addr24), val)
}

func (b *Bus) readTaskPhysByte(task byte, page byte, addr uint16) byte {
	return b.readTaskPhysByte24(task, (uint32(page)<<16)|uint32(addr))
}

func (b *Bus) writeTaskPhysByte(task byte, page byte, addr uint16, val byte) {
	b.writeTaskPhysByte24(task, (uint32(page)<<16)|uint32(addr), val)
}

func (b *Bus) executeDMACopy() {
	count := b.DmaCount
	if count == 0 {
		b.DmaStatus = 1 // OKAY
		return
	}

	srcTask := b.DmaSrcTask
	srcAddr := b.DmaSrcAddr
	dstTask := b.DmaDstTask
	dstAddr := b.DmaDstAddr

	for i := uint32(0); i < count; i++ {
		val := b.readTaskPhysByte24(srcTask, srcAddr+i)
		b.writeTaskPhysByte24(dstTask, dstAddr+i, val)
	}

	b.DmaStatus = 1 // OKAY
}

func (b *Bus) purgeTaskMem(task uint8) {
	if task == 0 {
		return // Never purge Task 0 (kernel)
	}
	b.TaskFlags[task] = 0
	for i := range b.Memory[task] {
		b.Memory[task][i] = 0
	}
	for s := 0; s < 8; s++ {
		b.EmbiggenMMap[task][s] = byte(s)
	}
	for blk := 0; blk < 256; blk++ {
		b.EmbiggenBlocks[task][blk] = nil
	}
}

// LoadDECBIntoTask zeroes memory and loads a DECB structure into the specified task.
func (b *Bus) LoadDECBIntoTask(task uint8, d *DECB) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Zero target task memory
	for i := range b.Memory[task] {
		b.Memory[task][i] = 0
	}
	if task == 0 && b.Engine == EngineDeep65280v2 {
		for i := range b.PhysRam {
			b.PhysRam[i] = 0
		}
		for i := 0; i < 8; i++ {
			b.MmuRegs[0][i] = byte(0x38 + i)
			b.MmuRegs[1][i] = byte(0x38 + i)
		}
	}
	for s := 0; s < 8; s++ {
		b.EmbiggenMMap[task][s] = byte(s)
	}
	for blk := 0; blk < 256; blk++ {
		b.EmbiggenBlocks[task][blk] = nil
	}

	for _, seg := range d.Segments {
		for i, v := range seg.Data {
			physAddr := seg.Addr + uint32(i)
			if b.Engine == EngineMulticomp09Fuzix {
				if physAddr < uint32(len(b.PhysRam)) {
					b.PhysRam[physAddr] = v
				}
				b.Memory[task][uint16(physAddr)] = v
			} else if b.Engine == EngineJamesBrown {
				if physAddr < 0x10000 {
					if physAddr >= 0xFFF0 {
						b.JbVectorRam[physAddr-0xFFF0] = v
					} else {
						b.PhysRam[b.jbPhysAddr(uint16(physAddr))] = v
					}
				} else {
					b.PhysRam[physAddr&b.PhysRamMask] = v
				}
				b.Memory[task][uint16(physAddr)] = v
			} else if b.Engine == EngineDeep65280v2 {
				if physAddr < 0x10000 {
					b.PhysRam[b.deepPhysAddr(uint16(physAddr))] = v
				} else {
					b.PhysRam[physAddr&b.PhysRamMask] = v
				}
				b.Memory[task][uint16(physAddr)] = v
			} else if b.Embiggen && physAddr >= 0x10000 {
				block := uint8(physAddr / 8192)
				offset := uint16(physAddr % 8192)
				*b.embiggenBytePtr(task, block, offset) = v
			} else {
				b.Memory[task][uint16(physAddr)] = v
			}
		}
	}

	if d.HasExec && task == 0 {
		// Set Reset Vector at $FFFE..$FFFF
		binary.BigEndian.PutUint16(b.Memory[0][0xFFFE:0x10000], d.ExecAddr)
		if b.Engine == EngineMulticomp09Fuzix {
			binary.BigEndian.PutUint16(b.PhysRam[0xFFFE:0x10000], d.ExecAddr)
		} else if b.Engine == EngineJamesBrown {
			b.JbVectorRam[0x0E] = byte(d.ExecAddr >> 8)
			b.JbVectorRam[0x0F] = byte(d.ExecAddr)
		} else if b.Engine == EngineDeep65280v2 {
			b.PhysRam[b.deepPhysAddr(0xFFFE)] = byte(d.ExecAddr >> 8)
			b.PhysRam[b.deepPhysAddr(0xFFFF)] = byte(d.ExecAddr)
		}
	}
}
