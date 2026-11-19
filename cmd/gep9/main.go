package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/strickyak/hatvan-os/gep9"
)

var (
	traceFlag      = flag.Bool("trace", false, "print instruction execution trace")
	maxCyclesFlag  = flag.Uint64("max-cycles", 0, "stop after maximum CPU cycles (0 = unlimited)")
	maxSecondsFlag = flag.Float64("max-seconds", 300, "stop after maximum real-time seconds (0 = unlimited)")
	tickHzFlag     = flag.Int("tick-hz", 5, "timer tick rate in Hz (0 = disabled)")
	cpuClockHz     = flag.Int("cpu-hz", 2000000, "simulated CPU clock speed in Hz (default 2MHz)")
	inputFlag      = flag.String("input", "", "initial console input to feed to the VM (e.g. \"mdir\\n\")")
	disk0Flag      = flag.String("disk0", "", "disk image file for /d0")
	disk1Flag      = flag.String("disk1", "", "disk image file for /d1")
	disk2Flag      = flag.String("disk2", "", "disk image file for /d2")
	disk3Flag      = flag.String("disk3", "", "disk image file for /d3")
	task1Flag       = flag.String("task1", "", "optional binary (DECB) to load into Task 1")
	task2Flag       = flag.String("task2", "", "optional binary (DECB) to load into Task 2")
	hypercallsFlag  = flag.Bool("hypercalls", false, "enable GOMAR-compatible hypercall traps ($12,$21,<hop>)")
	printCyclesFlag = flag.Bool("print-cycles", false, "print total CPU cycles executed on finish")
	curlyEscapeFlag      = flag.Bool("curly-escape", true, "escape unusual characters as '{%d}'")
	traceTrapFlag        = flag.Bool("trace-trap", false, "print system call trap trace to stderr")
	sharedCurtainFlag    = flag.String("shared-curtain", "0xE000", "shared memory curtain address for tasks 0, 1, and 2")
	engineFlag           = flag.String("engine", "hatvan", "emulation engine: \"hatvan\" (default), \"flat65280v2\", \"deep65280v2\", \"multicomp09fuzix\", or \"jamesbrown\"")
	ramFlag              = flag.String("ram", "512k", "RAM size for deep65280v2: \"128k\", \"256k\", \"512k\", or \"2m\"")
	embiggenFlag         = flag.Bool("embiggen", false, "enable EMBIGGEN 8KB page mapping at $FF40..$FF47")
	coco6BitDacOutFlag   = flag.String("coco-6bit-dac-out", "", "write 8000 Hz 8-bit unsigned mono WAV from CoCo 6-bit DAC at $FF20 (assuming 2*0.89 MHz clock)")
	coco3GimeTimerFlag   = flag.Bool("coco3-gime-timer", false, "enable CoCo 3 GIME programmable timer ($FF90..$FF95)")
	jamesBrownFlag       = flag.Bool("jamesbrown", false, "emulate tfr911h_jamesbrown (256KB CoCo 3 GIME/MMU, Track-34 boot, Becker/Info/Audio/RTC)")
	tetherStdioFlag      = flag.Bool("tether-stdio", false, "speak tether COBS wire protocol over stdin/stdout (tunneling console + foggynet Becker serial)")
	tetherListenFlag     = flag.String("tether-listen", "", "listen on TCP <host:port> for a tether COBS wire connection")
	cobsChecksumsFlag    = flag.Bool("cobs-checksums", true, "use 1's-complement checksums on tether COBS packets")
)

func main() {
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: gep9 [options] <program.decb|system.img> [listing.list ...]\n\nOptions:\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	if *traceTrapFlag {
		os.Setenv("HATVAN_TRACE_TRAP", "1")
	}

	var explicitCurly, explicitMaxSec bool
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "curly-escape":
			explicitCurly = true
		case "max-seconds":
			explicitMaxSec = true
		}
	})

	if *jamesBrownFlag {
		*engineFlag = "jamesbrown"
	}

	args := flag.Args()
	var binPath string
	var listPaths []string
	if *engineFlag == "jamesbrown" {
		for _, a := range args {
			lower := strings.ToLower(a)
			if strings.HasSuffix(lower, ".list") || strings.HasSuffix(lower, ".lst") || strings.HasSuffix(lower, ".listing") {
				listPaths = append(listPaths, a)
			} else if *disk0Flag == "" && strings.HasSuffix(lower, ".dsk") {
				*disk0Flag = a
			} else if binPath == "" {
				binPath = a
			}
		}
		if *disk0Flag == "" && binPath == "" {
			fmt.Fprintf(os.Stderr, "Usage: gep9 --jamesbrown -disk0 <tfr911-jamesbrown.dsk> [options]\n")
			os.Exit(1)
		}
		if !explicitCurly {
			*curlyEscapeFlag = false
		}
		if !explicitMaxSec {
			*maxSecondsFlag = 0
		}
	} else {
		if len(args) < 1 {
			flag.Usage()
			os.Exit(1)
		}
		binPath = args[0]
		for _, a := range args[1:] {
			if strings.HasSuffix(a, ".list") || strings.HasSuffix(a, ".lst") || strings.HasSuffix(a, ".listing") {
				listPaths = append(listPaths, a)
			}
		}
	}

	// 1. Initialize Bus and CPU
	bus := gep9.NewBus()
	switch *engineFlag {
	case "hatvan":
		bus.Engine = gep9.EngineHatvan
	case "flat65280v2":
		bus.Engine = gep9.EngineFlat65280v2
	case "deep65280v2":
		bus.Engine = gep9.EngineDeep65280v2
	case "multicomp09fuzix", "multicomp09fuxiz":
		bus.Engine = gep9.EngineMulticomp09Fuzix
	case "jamesbrown":
		bus.Engine = gep9.EngineJamesBrown
	default:
		fmt.Fprintf(os.Stderr, "Error: unknown engine %q (must be \"hatvan\", \"flat65280v2\", \"deep65280v2\", \"multicomp09fuzix\", or \"jamesbrown\")\n", *engineFlag)
		os.Exit(1)
	}

	if bus.Engine == gep9.EngineDeep65280v2 || bus.Engine == gep9.EngineMulticomp09Fuzix {
		var ramBytes int
		switch strings.ToLower(*ramFlag) {
		case "128k", "128kb":
			ramBytes = 128 * 1024
		case "256k", "256kb":
			ramBytes = 256 * 1024
		case "512k", "512kb":
			ramBytes = 512 * 1024
		case "2m", "2mb", "2048k", "2048kb":
			ramBytes = 2048 * 1024
		default:
			fmt.Fprintf(os.Stderr, "Error: invalid -ram %q (must be \"128k\", \"256k\", \"512k\", or \"2m\")\n", *ramFlag)
			os.Exit(1)
		}
		if err := bus.SetRamSize(ramBytes); err != nil {
			fmt.Fprintf(os.Stderr, "Error setting RAM size: %v\n", err)
			os.Exit(1)
		}
	}

	if bus.Engine == gep9.EngineHatvan && *sharedCurtainFlag != "" {
		s := strings.TrimPrefix(*sharedCurtainFlag, "0x")
		s = strings.TrimPrefix(s, "$")
		if v, err := strconv.ParseUint(s, 16, 32); err == nil {
			bus.SharedMemoryCurtain = uint32(v)
		}
	}
	if *embiggenFlag {
		bus.Embiggen = true
	}
	if *coco6BitDacOutFlag != "" {
		bus.Coco6BitDacEnabled = true
	}
	if *coco3GimeTimerFlag {
		bus.Coco3GimeTimerEnabled = true
	}
	bus.CurlyEscape = *curlyEscapeFlag
	cpu := gep9.NewCPU(bus)
	cpu.EnableHypercalls = *hypercallsFlag

	// Attach disk images if specified
	attachDisk(bus, 0, *disk0Flag)
	attachDisk(bus, 1, *disk1Flag)
	attachDisk(bus, 2, *disk2Flag)
	attachDisk(bus, 3, *disk3Flag)

	// 2. Load program binary or Track-34 boot (for --jamesbrown)
	var decb *gep9.DECB
	if bus.Engine == gep9.EngineJamesBrown && binPath == "" {
		if err := bus.BootJamesBrownFromDisk0(); err != nil {
			fmt.Fprintf(os.Stderr, "Error booting jamesbrown from drive 0: %v\n", err)
			os.Exit(1)
		}
		cpu.Reset()
	} else {
		fileData, err := os.ReadFile(binPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error reading binary %q: %v\n", binPath, err)
			os.Exit(1)
		}

		isRaw := strings.HasSuffix(strings.ToLower(binPath), ".img") ||
			strings.HasSuffix(strings.ToLower(binPath), ".rom") ||
			len(fileData) == 65536

		if isRaw {
			if len(fileData) > 65536 {
				fmt.Fprintf(os.Stderr, "Error: raw image %q exceeds 64KB (%d bytes)\n", binPath, len(fileData))
				os.Exit(1)
			}
			if bus.Engine == gep9.EngineJamesBrown {
				bus.InitJamesBrown()
			}
			if err := bus.LoadRawImage(fileData); err != nil {
				fmt.Fprintf(os.Stderr, "Error loading raw image %q: %v\n", binPath, err)
				os.Exit(1)
			}
			cpu.Reset()
		} else {
			if bus.Engine == gep9.EngineJamesBrown {
				bus.InitJamesBrown()
			}
			decb, err = gep9.LoadDECBFile(binPath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error loading DECB file %q: %v\n", binPath, err)
				os.Exit(1)
			}
			bus.LoadDECBIntoTask(0, decb)
			cpu.Reset()
			if decb.HasExec {
				cpu.PC = decb.ExecAddr
			}
			if (*coco6BitDacOutFlag != "" || *coco3GimeTimerFlag) &&
				(bus.Engine == gep9.EngineFlat65280v2 || bus.Engine == gep9.EngineDeep65280v2) &&
				cpu.S == 0 {
				// Install top-level RTS exit trampoline at $01FC: LDA #$FC; STA $FF87
				bus.WriteByte(0x01FC, 0x86)
				bus.WriteByte(0x01FD, 0xFC)
				bus.WriteByte(0x01FE, 0xB7)
				bus.WriteByte(0x01FF, 0xFF)
				bus.WriteByte(0x0200, 0x87)
				bus.WriteWord(0x01FA, 0x01FC)
				cpu.S = 0x01FA
			}
		}
	}

	// Load Task 1 and Task 2 only for Hatvan engine
	if bus.Engine == gep9.EngineHatvan {
		task1Path := *task1Flag
		if task1Path == "" {
			candidate := filepath.Join(filepath.Dir(binPath), "rbf_6809.decb")
			if _, err := os.Stat(candidate); err == nil {
				task1Path = candidate
			}
		}
		if task1Path != "" {
			d1, err := gep9.LoadDECBFile(task1Path)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error loading Task 1 DECB %q: %v\n", task1Path, err)
				os.Exit(1)
			}
			bus.LoadDECBIntoTask(1, d1)
		}

		task2Path := *task2Flag
		if task2Path == "" {
			candidate := filepath.Join(filepath.Dir(binPath), "procfs_6809.decb")
			if _, err := os.Stat(candidate); err == nil {
				task2Path = candidate
			}
		}
		if task2Path != "" {
			d2, err := gep9.LoadDECBFile(task2Path)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error loading Task 2 DECB %q: %v\n", task2Path, err)
				os.Exit(1)
			}
			bus.LoadDECBIntoTask(2, d2)
		}
	}

	// 3. Scan for OS-9 modules in memory
	modules := gep9.ScanOS9Modules(bus.Memory[0][:], 0x0000, 0xFF00)
	modulesByName := make(map[string]*gep9.OS9LoadedModule)
	for _, m := range modules {
		modulesByName[m.Name] = m
	}

	// 4. Load optional .list files and offset-adjust them if matching an OS-9 module
	var listings []*gep9.Listing
	for _, lp := range listPaths {
		l, err := gep9.LoadListingFile(lp)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to load listing %q: %v\n", lp, err)
			continue
		}
		if mod, ok := modulesByName[l.ModuleName]; ok {
			offsetListing := l.OffsetCopy(mod.BaseAddr)
			listings = append(listings, offsetListing)
		} else {
			listings = append(listings, l)
		}
	}

	// 5. Setup console / tether wire I/O
	var tetherSess *gep9.TetherSession
	var tetherConn net.Conn
	stdinCh := make(chan byte, 1024)
	initialInputPending := false

	if *tetherStdioFlag {
		tetherSess = gep9.StartTetherSession(os.Stdin, os.Stdout, bus, *cobsChecksumsFlag)
		if *inputFlag != "" {
			bus.EnqueueString(unescapeString(*inputFlag))
		}
	} else if *tetherListenFlag != "" {
		ln, err := net.Listen("tcp", *tetherListenFlag)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listening on %q: %v\n", *tetherListenFlag, err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "[gep9: waiting for tether connection on %s]\n", ln.Addr().String())
		conn, err := ln.Accept()
		_ = ln.Close()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error accepting tether connection: %v\n", err)
			os.Exit(1)
		}
		tetherConn = conn
		tetherSess = gep9.StartTetherSession(conn, conn, bus, *cobsChecksumsFlag)
		if *inputFlag != "" {
			bus.EnqueueString(unescapeString(*inputFlag))
		}
	} else {
		go func() {
			buf := make([]byte, 256)
			for {
				n, err := os.Stdin.Read(buf)
				if n > 0 {
					for i := 0; i < n; i++ {
						stdinCh <- buf[i]
					}
				}
				if err != nil {
					close(stdinCh)
					return
				}
			}
		}()

		if *inputFlag != "" {
			initialInputPending = true
			bus.EnqueueString(unescapeString(*inputFlag))
		} else {
			bus.StdinChan = stdinCh
		}
	}

	const cocoDacCpuHz = 1780000 // 2 * 0.89 MHz (CoCo 3)
	const cocoDacSampleRate = 8000
	var dacCycleAccum uint64
	var dacSamples []byte

	var flushOnce bool
	flushDisks := func() {
		if flushOnce {
			return
		}
		flushOnce = true
		diskPaths := []string{*disk0Flag, *disk1Flag, *disk2Flag, *disk3Flag}
		for i, p := range diskPaths {
			if i < len(bus.DiskFiles) && bus.DiskFiles[i] != nil {
				_ = bus.DiskFiles[i].Sync()
				_ = bus.DiskFiles[i].Close()
				bus.DiskFiles[i] = nil
				continue
			}
			if p != "" && i < len(bus.Disks) && bus.Disks[i] != nil {
				if err := os.WriteFile(p, bus.Disks[i], 0644); err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to flush disk image %q: %v\n", p, err)
				}
			}
		}
		if *coco6BitDacOutFlag != "" {
			if err := writeWavFile(*coco6BitDacOutFlag, dacSamples, cocoDacSampleRate); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to write WAV file %q: %v\n", *coco6BitDacOutFlag, err)
			}
		}
		if tetherConn != nil {
			_ = tetherConn.Close()
		}
	}
	defer flushDisks()

	bus.OnHalt = func(code int) {
		if *traceFlag || *printCyclesFlag || os.Getenv("HATVAN_PRINT_CYCLES") != "" {
			fmt.Fprintf(os.Stderr, "[gep9 finished: %d total cycles executed]\n", cpu.Cycles)
		}
		if tetherSess != nil {
			tetherSess.SendShutdown(code)
			tetherSess.Close()
		}
		flushDisks()
		os.Exit(code)
	}

	if *traceFlag {
		bus.OnWrite = func(addr uint16, val byte) {
			fmt.Fprintf(os.Stderr, "   %04X <- %02X\n", addr, val)
		}
	}

	// Catch SIGINT cleanly
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		fmt.Fprintln(os.Stderr, "\n[gep9: interrupted by signal]")
		flushDisks()
		printRegisters(cpu)
		os.Exit(0)
	}()

	// 6. Execution loop
	var cyclesSinceTick uint64
	var cyclesPerTick uint64
	var cyclesSinceInputCheck uint64
	if *tickHzFlag > 0 && *cpuClockHz > 0 {
		cyclesPerTick = uint64(*cpuClockHz / *tickHzFlag)
	}

	startTime := time.Now()
	var maxDuration time.Duration
	if *maxSecondsFlag > 0 {
		maxDuration = time.Duration(*maxSecondsFlag * float64(time.Second))
	}

	type historyEntry struct {
		task       byte
		pc         uint16
		op         byte
		a, b       byte
		x, y, u, s uint16
	}
	var history [4096]historyEntry
	var hIdx int
	formatEntry := func(e historyEntry) string {
		return fmt.Sprintf("T=%d PC=%04X op=%02X A=%02X B=%02X X=%04X Y=%04X U=%04X S=%04X",
			e.task, e.pc, e.op, e.a, e.b, e.x, e.y, e.u, e.s)
	}
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "=== PANIC CRASH TRACE (last %d instructions) ===\n", len(history))
			for i := 0; i < len(history); i++ {
				idx := (hIdx + i) % len(history)
				if history[idx].pc != 0 || history[idx].op != 0 {
					fmt.Fprintln(os.Stderr, formatEntry(history[idx]))
				}
			}
			panic(r)
		}
	}()

	// Real-time 60 Hz wall-clock VBORD IRQ ticker for interactive --jamesbrown
	jbWallClock60Hz := bus.Engine == gep9.EngineJamesBrown && *maxCyclesFlag == 0
	if jbWallClock60Hz {
		go func() {
			ticker := time.NewTicker(time.Second / 60)
			defer ticker.Stop()
			for range ticker.C {
				bus.JamesBrownTick60Hz()
			}
		}()
	}

	for !cpu.Halted {
		pc := cpu.PC
		history[hIdx] = historyEntry{
			task: bus.CurrentTask,
			pc:   pc,
			op:   bus.ReadByte(pc),
			a:    cpu.A,
			b:    cpu.B,
			x:    cpu.X,
			y:    cpu.Y,
			u:    cpu.U,
			s:    cpu.S,
		}
		hIdx = (hIdx + 1) % len(history)

		if *traceFlag {
			src := lookupSource(pc, decb, listings)
			fmt.Fprintf(os.Stderr, "PC=%04X  A=%02X B=%02X X=%04X Y=%04X U=%04X S=%04X CC=%s  %s\n",
				pc, cpu.A, cpu.B, cpu.X, cpu.Y, cpu.U, cpu.S, formatCC(cpu.CC), src)
		}

		c := cpu.Step()
		if c == 0 {
			break
		}

		if jbWallClock60Hz && (cpu.Waiting || cpu.SyncWaiting) && bus.WakeChan != nil {
			select {
			case <-bus.WakeChan:
			case <-time.After(1 * time.Millisecond):
			}
		}

		if *coco3GimeTimerFlag || bus.Engine == gep9.EngineJamesBrown {
			bus.AdvanceGimeTimer(uint64(c))
		}

		if *coco6BitDacOutFlag != "" {
			dacCycleAccum += uint64(c) * cocoDacSampleRate
			for dacCycleAccum >= cocoDacCpuHz {
				dacCycleAccum -= cocoDacCpuHz
				dacSamples = append(dacSamples, bus.Dac6BitSample*4)
			}
		}

		if cyclesPerTick > 0 && bus.Engine == gep9.EngineHatvan {
			cyclesSinceTick += uint64(c)
			if cyclesSinceTick >= cyclesPerTick {
				cyclesSinceTick -= cyclesPerTick
				bus.TimerTick()
			}
		} else if bus.Engine == gep9.EngineJamesBrown && !jbWallClock60Hz {
			cyclesSinceTick += uint64(c)
			cpt := uint64(*cpuClockHz / 60)
			if cpt > 0 && cyclesSinceTick >= cpt {
				cyclesSinceTick %= cpt
				bus.JamesBrownTick60Hz()
			}
		} else if bus.Engine == gep9.EngineFlat65280v2 || bus.Engine == gep9.EngineDeep65280v2 {
			cyclesSinceTick += uint64(c)
			cpt := bus.ClockCyclesPerTick(*cpuClockHz)
			if cpt > 0 && cyclesSinceTick >= cpt {
				cyclesSinceTick %= cpt
				bus.ClockTick()
			}
		} else if bus.Engine == gep9.EngineMulticomp09Fuzix {
			cyclesSinceTick += uint64(c)
			cpt := uint64(*cpuClockHz / 50)
			if cpt > 0 && cyclesSinceTick >= cpt {
				cyclesSinceTick %= cpt
				bus.McTimerTick()
			}
		}

		cyclesSinceInputCheck += uint64(c)
		if cyclesSinceInputCheck >= 32768 {
			cyclesSinceInputCheck = 0
			if maxDuration > 0 && time.Since(startTime) >= maxDuration {
				fmt.Fprintf(os.Stderr, "\n[gep9: reached maximum realtime limit of %.1f seconds]\n", *maxSecondsFlag)
				printRegisters(cpu)
				for i := 0; i < len(history); i++ {
					idx := (hIdx + i) % len(history)
					if history[idx].pc != 0 || history[idx].op != 0 {
						fmt.Fprintln(os.Stderr, formatEntry(history[idx]))
					}
				}
				break
			}
			if initialInputPending {
				if bus.ConsoleInEmpty() {
					initialInputPending = false
					bus.StdinChan = stdinCh
					bus.PollStdin()
				}
			} else {
				bus.PollStdin()
			}
		}

		if *maxCyclesFlag > 0 && cpu.Cycles >= *maxCyclesFlag {
			fmt.Fprintf(os.Stderr, "\n[gep9: reached maximum cycle limit %d]\n", *maxCyclesFlag)
			break
		}
	}

	if *traceFlag || *printCyclesFlag || os.Getenv("HATVAN_PRINT_CYCLES") != "" {
		fmt.Fprintf(os.Stderr, "[gep9 finished: %d total cycles executed]\n", cpu.Cycles)
	}

	flushDisks()

	if cpu.Halted {
		os.Exit(cpu.ExitCode)
	}
}

func unescapeString(s string) string {
	s = strings.ReplaceAll(s, `\n`, "\n")
	s = strings.ReplaceAll(s, `\r`, "\r")
	s = strings.ReplaceAll(s, `\t`, "\t")
	s = strings.ReplaceAll(s, `\d`, "\x04")
	s = strings.ReplaceAll(s, `\x04`, "\x04")
	return s
}

func attachDisk(b *gep9.Bus, drive int, path string) {
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: cannot load disk image %q for drive %d: %v\n", path, drive, err)
		return
	}
	b.Disks[drive] = data
	b.DiskPaths[drive] = path
	if b.Engine == gep9.EngineJamesBrown {
		if f, err := os.OpenFile(path, os.O_RDWR, 0644); err == nil {
			b.DiskFiles[drive] = f
		}
	}
}

func lookupSource(pc uint16, decb *gep9.DECB, listings []*gep9.Listing) string {
	// 1. Check DECB absolute source lines
	if decb != nil {
		if line, ok := decb.AbsLines[pc]; ok {
			return fmt.Sprintf("(%d) %s", line.LineNum, line.Text)
		}
	}
	// 2. Check external .list files
	for _, l := range listings {
		if line, ok := l.LinesByAddr[pc]; ok {
			if l.ModuleName != "" {
				return fmt.Sprintf("[%s:%d] %s", l.ModuleName, line.LineNum, line.Text)
			}
			return fmt.Sprintf("(%d) %s", line.LineNum, line.Text)
		}
	}
	// 3. Check DECB absolute symbols
	if decb != nil {
		if sym, ok := decb.AbsSymbolsByAddr[pc]; ok {
			return fmt.Sprintf("<%s>", sym)
		}
	}
	return ""
}

func formatCC(cc byte) string {
	chars := []byte("EFHINZVC")
	var sb strings.Builder
	sb.WriteByte('[')
	for i := 7; i >= 0; i-- {
		if (cc & (1 << i)) != 0 {
			sb.WriteByte(chars[7-i])
		} else {
			sb.WriteByte('.')
		}
	}
	sb.WriteByte(']')
	return sb.String()
}

func printRegisters(cpu *gep9.CPU) {
	fmt.Fprintf(os.Stderr, "CPU State: PC=%04X A=%02X B=%02X X=%04X Y=%04X U=%04X S=%04X DP=%02X CC=%02X %s MD=%02X\n",
		cpu.PC, cpu.A, cpu.B, cpu.X, cpu.Y, cpu.U, cpu.S, cpu.DP, cpu.CC, formatCC(cpu.CC), cpu.MD)
}

func writeWavFile(path string, samples []byte, sampleRate uint32) error {
	dataLen := uint32(len(samples))
	buf := make([]byte, 44+len(samples))
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], 36+dataLen)
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)         // PCM fmt chunk size
	binary.LittleEndian.PutUint16(buf[20:22], 1)          // AudioFormat = 1 (PCM)
	binary.LittleEndian.PutUint16(buf[22:24], 1)          // NumChannels = 1 (mono)
	binary.LittleEndian.PutUint32(buf[24:28], sampleRate) // SampleRate = 8000
	binary.LittleEndian.PutUint32(buf[28:32], sampleRate) // ByteRate = 8000 * 1 * 1
	binary.LittleEndian.PutUint16(buf[32:34], 1)          // BlockAlign = 1
	binary.LittleEndian.PutUint16(buf[34:36], 8)          // BitsPerSample = 8 (unsigned)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], dataLen)
	copy(buf[44:], samples)
	return os.WriteFile(path, buf, 0644)
}
