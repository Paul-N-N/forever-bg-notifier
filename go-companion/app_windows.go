package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// The window and tray icon, in plain Windows calls. The same in
// forever-bg-notifier and desk-companion. Everything on *window runs on
// the one thread that made the window; others go through later().

var (
	libKernel = syscall.NewLazyDLL("kernel32.dll")
	libUser   = syscall.NewLazyDLL("user32.dll")
	libShell  = syscall.NewLazyDLL("shell32.dll")
	libGdi    = syscall.NewLazyDLL("gdi32.dll")
	libReg    = syscall.NewLazyDLL("advapi32.dll")

	pAllocConsole          = libKernel.NewProc("AllocConsole")
	pFreeConsole           = libKernel.NewProc("FreeConsole")
	pGetConsoleProcessList = libKernel.NewProc("GetConsoleProcessList")
	pSetStdHandle          = libKernel.NewProc("SetStdHandle")
	pCreateMutex           = libKernel.NewProc("CreateMutexW")
	pCreateEvent           = libKernel.NewProc("CreateEventW")
	pOpenEvent             = libKernel.NewProc("OpenEventW")
	pSetEvent              = libKernel.NewProc("SetEvent")
	pGetModuleHandle       = libKernel.NewProc("GetModuleHandleW")
	pMoveMemory            = libKernel.NewProc("RtlMoveMemory")

	pRegisterClass       = libUser.NewProc("RegisterClassExW")
	pRegisterMessage     = libUser.NewProc("RegisterWindowMessageW")
	pCreateWindow        = libUser.NewProc("CreateWindowExW")
	pDefWindowProc       = libUser.NewProc("DefWindowProcW")
	pShowWindow          = libUser.NewProc("ShowWindow")
	pIsIconic            = libUser.NewProc("IsIconic")
	pIsWindowVisible     = libUser.NewProc("IsWindowVisible")
	pSetForegroundWindow = libUser.NewProc("SetForegroundWindow")
	pAllowSetForeground  = libUser.NewProc("AllowSetForegroundWindow")
	pFindWindow          = libUser.NewProc("FindWindowW")
	pMoveWindow          = libUser.NewProc("MoveWindow")
	pGetClientRect       = libUser.NewProc("GetClientRect")
	pGetMessage          = libUser.NewProc("GetMessageW")
	pTranslateMessage    = libUser.NewProc("TranslateMessage")
	pDispatchMessage     = libUser.NewProc("DispatchMessageW")
	pIsDialogMessage     = libUser.NewProc("IsDialogMessageW")
	pPostMessage         = libUser.NewProc("PostMessageW")
	pSendMessage         = libUser.NewProc("SendMessageW")
	pSetTimer            = libUser.NewProc("SetTimer")
	pSetWindowText       = libUser.NewProc("SetWindowTextW")
	pRedrawWindow        = libUser.NewProc("RedrawWindow")
	pInvalidateRect      = libUser.NewProc("InvalidateRect")
	pLoadImage           = libUser.NewProc("LoadImageW")
	pLoadCursor          = libUser.NewProc("LoadCursorW")
	pGetSystemMetrics    = libUser.NewProc("GetSystemMetrics")
	pGetDpiForSystem     = libUser.NewProc("GetDpiForSystem")
	pGetSysColorBrush    = libUser.NewProc("GetSysColorBrush")
	pGetSysColor         = libUser.NewProc("GetSysColor")
	pMessageBox          = libUser.NewProc("MessageBoxW")
	pCreatePopupMenu     = libUser.NewProc("CreatePopupMenu")
	pAppendMenu          = libUser.NewProc("AppendMenuW")
	pTrackPopupMenu      = libUser.NewProc("TrackPopupMenu")
	pDestroyMenu         = libUser.NewProc("DestroyMenu")
	pGetCursorPos        = libUser.NewProc("GetCursorPos")

	pShellNotifyIcon = libShell.NewProc("Shell_NotifyIconW")
	pShellExecute    = libShell.NewProc("ShellExecuteW")
	pCreateFont      = libGdi.NewProc("CreateFontW")
	pSetTextColor    = libGdi.NewProc("SetTextColor")
	pSetBkColor      = libGdi.NewProc("SetBkColor")

	pRegSetKeyValue    = libReg.NewProc("RegSetKeyValueW")
	pRegGetValue       = libReg.NewProc("RegGetValueW")
	pRegDeleteKeyValue = libReg.NewProc("RegDeleteKeyValueW")
)

const (
	wmSize           = 0x0005
	wmClose          = 0x0010
	wmGetMinMaxInfo  = 0x0024
	wmSetFont        = 0x0030
	wmContextMenu    = 0x007B
	wmSetIcon        = 0x0080
	wmCommand        = 0x0111
	wmSysCommand     = 0x0112
	wmTimer          = 0x0113
	wmCtlColorStatic = 0x0138
	wmTray           = 0x8001 // WM_APP + 1
	wmShow           = 0x8002 // from a second copy
	wmLater          = 0x8003

	ninSelect       = 0x0400
	ninKeySelect    = 0x0401
	ninBalloonClick = 0x0405

	scMinimize   = 0xF020
	emSetSel     = 0x00B1
	emReplaceSel = 0x00C2
	emLimitText  = 0x00C5

	swHide           = 0
	swShowNoActivate = 4
	swShow           = 5
	swRestore        = 9

	mbYesNoCancel = 0x3
	mbYesNo       = 0x4
	mbQuestion    = 0x20
	mbError       = 0x10
	idYes         = 6
	idNo          = 7

	startfUseShowWindow = 1
	noConsoleWindow     = 0x08000000
	alreadyExists       = syscall.Errno(183)

	handoffEnv = "COMPANION_HANDOFF" // <event>|<old version>|<strict or empty>

	handoffLimit = 30 * time.Second
	settleTime   = 3 * time.Second // a new version has to survive this long
)

// Commands of the buttons and the tray menu.
const (
	cmdOpen = 100 + iota
	cmdTest
	cmdConfig
	cmdQuit
	cmdCloseToTray
	cmdStartup
	cmdAutoUpdate
	cmdCheckUpdate
)

type (
	point   struct{ x, y int32 }
	rect    struct{ left, top, right, bottom int32 }
	message struct {
		hwnd           uintptr
		id             uint32
		wParam, lParam uintptr
		time           uint32
		at             point
	}
	minMaxInfo struct{ reserved, maxSize, maxPosition, minTrack, maxTrack point }
	wndClass   struct {
		size, style                        uint32
		proc                               uintptr
		clsExtra, wndExtra                 int32
		instance, icon, cursor, background uintptr
		menu, name                         *uint16
		smallIcon                          uintptr
	}
	notifyIcon struct {
		size                uint32
		hwnd                uintptr
		id, flags, callback uint32
		icon                uintptr
		tip                 [128]uint16
		state, stateMask    uint32
		info                [256]uint16
		version             uint32
		infoTitle           [64]uint16
		infoFlags           uint32
		guid                [16]byte
		balloonIcon         uintptr
	}
)

func wide(s string) *uint16 {
	p, _ := syscall.UTF16PtrFromString(strings.ReplaceAll(s, "\x00", ""))
	return p
}

// text16 marks text for win.
type text16 string

// win makes one Windows call. It keeps texts and pointers in args alive
// until the call is over, which a bare uintptr would not.
func win(p *syscall.LazyProc, args ...any) uintptr {
	r, _ := winErr(p, args...)
	return r
}

func winErr(p *syscall.LazyProc, args ...any) (uintptr, error) {
	raw := make([]uintptr, len(args))
	keep := make([]unsafe.Pointer, len(args))
	for i, arg := range args {
		switch v := arg.(type) {
		case text16:
			keep[i] = unsafe.Pointer(wide(string(v)))
			raw[i] = uintptr(keep[i])
		case unsafe.Pointer:
			keep[i] = v
			raw[i] = uintptr(v)
		case uintptr:
			raw[i] = v
		case int:
			raw[i] = uintptr(v)
		case int32:
			raw[i] = uintptr(v)
		default:
			panic(fmt.Sprintf("win: %T", arg))
		}
	}
	r, _, err := p.Call(raw...)
	runtime.KeepAlive(keep)
	return r, err
}

// put copies s into a fixed field, cut to fit.
func put(dst []uint16, s string) {
	src := syscall.StringToUTF16(strings.ReplaceAll(s, "\x00", ""))
	n := copy(dst[:len(dst)-1], src)
	clear(dst[n:])
}

// ---------------------------------------------------------------- start

// wantsWindow says whether to open the window: when asked to, or when
// nobody started the program from a terminal.
func wantsWindow(window, tray bool) bool {
	if window || tray {
		return true
	}
	// The processes on this console: none when the manifest kept Windows
	// from making one, only us when Windows made it for us.
	var ids [4]uint32
	n := win(pGetConsoleProcessList, unsafe.Pointer(&ids[0]), uintptr(len(ids)))
	return n <= 1
}

// startedMinimised is true for a shortcut set to "Run: Minimized".
func startedMinimised() bool {
	var si syscall.StartupInfo
	if syscall.GetStartupInfo(&si) != nil || si.Flags&startfUseShowWindow == 0 {
		return false
	}
	return si.ShowWindow == 2 || si.ShowWindow == 6 || si.ShowWindow == 7
}

// inConsole runs questions in a console of their own.
func inConsole(ask func()) {
	win(pAllocConsole)
	in, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer in.Close()
	out, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer out.Close()
	oldIn, oldOut, oldErr := os.Stdin, os.Stdout, os.Stderr
	os.Stdin, os.Stdout, os.Stderr = in, out, out
	ask()
	os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr
	win(pFreeConsole)
}

// instance is the mutex that keeps it to one running copy.
type instance struct {
	name   string
	handle syscall.Handle
}

func (i *instance) take() bool {
	h, err := winErr(pCreateMutex, 0, 0, text16(i.name))
	if h != 0 && err == alreadyExists {
		syscall.CloseHandle(syscall.Handle(h))
		return false
	}
	i.handle = syscall.Handle(h)
	return true
}

func (i *instance) release() {
	if i.handle != 0 {
		syscall.CloseHandle(i.handle)
		i.handle = 0
	}
}

// showOther brings up the window of the copy that is already running.
func showOther(class string) {
	for try := 0; try < 20; try++ { // it may just be starting
		if hwnd := win(pFindWindow, text16(class), 0); hwnd != 0 {
			win(pAllowSetForeground, ^uintptr(0)) // any process
			win(pPostMessage, hwnd, wmShow, 0, 0)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// runApp shows the window and starts work. It returns when another copy
// is running or the window can't be made; Quit ends the program.
func runApp(a *app) error {
	runtime.LockOSThread()
	handoff := os.Getenv(handoffEnv)
	os.Unsetenv(handoffEnv)
	class := a.id + "Window"
	one := &instance{name: `Local\` + a.id}
	if !one.take() {
		showOther(class)
		return nil
	}
	win(pFreeConsole)
	if a.setup != nil && !a.tray && handoff == "" {
		inConsole(a.setup)
	}

	a.prepare()
	keepCrashes(a.log)
	if err := a.log.capture(); err != nil {
		return err
	}
	w := &window{a: a, one: one, class: class}
	if err := w.create(); err != nil {
		win(pMessageBox, 0, text16(err.Error()), text16(a.name), mbError)
		return err
	}
	a.mu.Lock()
	a.alert = func(title, text string) { w.later(func() { w.notify(title, text) }) }
	a.mu.Unlock()
	event, from, strict := splitHandoff(handoff)
	if event != "" {
		a.logf("%s: updated from %s to %s", a.name, from, a.version)
	} else {
		a.logf("%s %s started", a.name, a.version)
	}
	go func() {
		err := a.work()
		if err == nil {
			err = errors.New("it stopped by itself")
		}
		a.logf("%v", err)
		a.setFailed(err)
	}()
	if event != "" {
		go reportReady(a, w, event, strict)
	}
	if u := a.updates; u != nil {
		u.probe, u.handoff, u.confirm = probeVersion, w.handoff, w.confirm
		go u.loop()
	}
	if !a.tray && !startedMinimised() {
		w.show(event == "")
	}
	w.loop()
	os.Exit(0)
	return nil
}

// keepCrashes lets Go write a crash into the log file, since there is
// no console: the runtime looks up the error handle when it needs it.
func keepCrashes(l *logbook) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		win(pSetStdHandle, ^uintptr(11), l.file.Fd()) // STD_ERROR_HANDLE, -12
	}
}

// ---------------------------------------------------------------- update

func splitHandoff(s string) (event, from string, strict bool) {
	parts := strings.Split(s, "|")
	if len(parts) != 3 {
		return "", "", false
	}
	return parts[0], parts[1], parts[2] == "strict"
}

// probeVersion starts the new exe just to ask for its version.
func probeVersion(exe string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), handoffLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--version")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: noConsoleWindow}
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// reportReady tells the old version that this one works. If work failed
// although it ran in the old version, this one gives way.
func reportReady(a *app, w *window, event string, strict bool) {
	time.Sleep(settleTime)
	if strict && a.failure() != "" {
		w.now(w.removeIcon)
		os.Exit(1)
	}
	const modifyState = 2
	if h := win(pOpenEvent, modifyState, 0, text16(event)); h != 0 {
		win(pSetEvent, h)
		syscall.CloseHandle(syscall.Handle(h))
	}
}

// handoff starts the exe that was swapped in and ends this process once
// it works. It returns only when it does not.
func (w *window) handoff(u *updater) error {
	a := w.a
	event := fmt.Sprintf(`Local\%sReady%d`, a.id, os.Getpid())
	h, err := winErr(pCreateEvent, 0, 1, 0, text16(event))
	if h == 0 {
		return err
	}
	defer syscall.CloseHandle(syscall.Handle(h))
	strict := "strict"
	if a.failure() != "" {
		strict = ""
	}
	visible := false
	w.now(func() {
		visible = w.visible()
		win(pShowWindow, w.hwnd, swHide)
		w.removeIcon()
		w.away = true
	})
	a.log.close()
	w.one.release()
	defer func() {
		w.one.take()
		a.log.open()
		keepCrashes(a.log)
		w.now(func() {
			w.away = false
			w.tick()
			if visible {
				win(pShowWindow, w.hwnd, swShowNoActivate)
			}
		})
	}()

	mode := "--tray"
	if visible {
		mode = "--window"
	}
	cmd := exec.Command(u.exe, append([]string{mode}, a.args...)...)
	cmd.Env = append(os.Environ(), handoffEnv+"="+event+"|"+a.version+"|"+strict)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: noConsoleWindow}
	if err := cmd.Start(); err != nil {
		return err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	for deadline := time.Now().Add(handoffLimit); time.Now().Before(deadline); {
		if r, _ := syscall.WaitForSingleObject(syscall.Handle(h), 200); r == syscall.WAIT_OBJECT_0 {
			os.Exit(0)
		}
		select {
		case err := <-ended:
			return fmt.Errorf("it ended right away (%v)", err)
		default:
		}
	}
	_ = cmd.Process.Kill()
	<-ended
	return fmt.Errorf("no sign of life within %v", handoffLimit)
}

// ---------------------------------------------------------------- window

const windowRows = 10

type window struct {
	a     *app
	one   *instance
	class string
	hwnd  uintptr
	dpi   int32

	labels, values [windowRows]uintptr
	logBox         uintptr
	buttons        []uintptr
	rows           []row // as shown
	logSeen        int
	logSize        int

	icon, badIcon  uintptr
	iconShown      bool
	shownBad       bool
	shownTip       string
	away           bool // the new version has the tray now
	taskbarCreated uint32

	mu    sync.Mutex
	tasks []func()
}

// later runs do on the window's thread.
func (w *window) later(do func()) {
	w.mu.Lock()
	w.tasks = append(w.tasks, do)
	w.mu.Unlock()
	win(pPostMessage, w.hwnd, wmLater, 0, 0)
}

// now is later, but waits until it is done.
func (w *window) now(do func()) {
	done := make(chan struct{})
	w.later(func() { defer close(done); do() })
	<-done
}

func (w *window) runTasks() {
	w.mu.Lock()
	tasks := w.tasks
	w.tasks = nil
	w.mu.Unlock()
	for _, do := range tasks {
		do()
	}
}

func (w *window) px(n int32) int32 { return n * w.dpi / 96 }

func (w *window) create() error {
	module := win(pGetModuleHandle, 0)
	w.dpi = 96
	if pGetDpiForSystem.Find() == nil {
		d := win(pGetDpiForSystem)
		w.dpi = int32(d)
	}
	metric := func(i uintptr) uintptr { n := win(pGetSystemMetrics, i); return n }
	load := func(name string, size uintptr) uintptr {
		const imageIcon = 1
		h := win(pLoadImage, module, text16(name), imageIcon, size, size, 0)
		return h
	}
	small, big := metric(49), metric(11) // SM_CXSMICON, SM_CXICON
	w.icon, w.badIcon = load("APP", small), load("BAD", small)
	cursor := win(pLoadCursor, 0, 32512) // the arrow
	msg := win(pRegisterMessage, text16("TaskbarCreated"))
	w.taskbarCreated = uint32(msg)

	const colorWindow = 5
	class := wndClass{proc: syscall.NewCallback(w.proc), instance: module, icon: load("APP", big),
		smallIcon: w.icon, cursor: cursor, background: colorWindow + 1, name: wide(w.class)}
	class.size = uint32(unsafe.Sizeof(class))
	if ok, err := winErr(pRegisterClass, unsafe.Pointer(&class)); ok == 0 {
		return fmt.Errorf("cannot make the window: %w", err)
	}
	const (
		overlapped = 0x00CF0000 // a normal window
		clipKids   = 0x02000000
		useDefault = 0x80000000
	)
	hwnd, err := winErr(pCreateWindow, 0, text16(w.class), text16(w.a.name+" "+w.a.version), overlapped|clipKids,
		useDefault, useDefault, uintptr(w.px(620)), uintptr(w.px(440)), 0, 0, module, 0)
	if hwnd == 0 {
		return fmt.Errorf("cannot make the window: %w", err)
	}
	w.hwnd = hwnd

	font := win(pCreateFont, uintptr(-w.px(12)), 0, 0, 0, 400, 0, 0, 0, 1, 0, 0, 5, 0, text16("Segoe UI"))
	control := func(class, text string, style, id uintptr) uintptr {
		const childVisible = 0x50000000
		h := win(pCreateWindow, 0, text16(class), text16(text), childVisible|style, 0, 0, 0, 0, hwnd, id, module, 0)
		win(pSendMessage, h, wmSetFont, font, 1)
		return h
	}
	const (
		noPrefix  = 0x80
		ellipsis  = 0x4000
		border    = 0x00800000
		vscroll   = 0x00200000
		tabStop   = 0x00010000
		multiline = 0x4
		readOnly  = 0x800
	)
	for i := range w.labels {
		w.labels[i] = control("STATIC", "", noPrefix, 0)
		w.values[i] = control("STATIC", "", noPrefix|ellipsis, 0)
	}
	w.logBox = control("EDIT", "", border|vscroll|tabStop|multiline|readOnly, 0)
	win(pSendMessage, w.logBox, emLimitText, 1<<20, 0)
	w.buttons = []uintptr{
		control("BUTTON", "Send test", tabStop, cmdTest),
		control("BUTTON", "Open config", tabStop, cmdConfig),
		control("BUTTON", "Quit", tabStop, cmdQuit),
	}
	win(pSetTimer, hwnd, 1, 1000, 0)
	w.tick()
	return nil
}

func (w *window) loop() {
	var m message
	for {
		r := win(pGetMessage, unsafe.Pointer(&m), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		if yes := win(pIsDialogMessage, w.hwnd, unsafe.Pointer(&m)); yes != 0 {
			continue // Tab and Enter
		}
		win(pTranslateMessage, unsafe.Pointer(&m))
		win(pDispatchMessage, unsafe.Pointer(&m))
	}
}

func (w *window) proc(hwnd, msg, wParam, lParam uintptr) uintptr {
	if w.hwnd == 0 { // still in CreateWindowEx
		r := win(pDefWindowProc, hwnd, msg, wParam, lParam)
		return r
	}
	switch uint32(msg) {
	case wmTimer:
		w.tick()
		return 0
	case wmLater:
		w.runTasks()
		return 0
	case wmShow:
		w.show(true)
		return 0
	case wmSize:
		const minimised = 1
		if wParam == minimised { // by Win+M, say
			w.hide()
		} else {
			w.layout()
		}
		return 0
	case wmSysCommand:
		if wParam&0xFFF0 == scMinimize {
			w.hide()
			return 0
		}
	case wmClose:
		w.closeButton()
		return 0
	case wmCommand:
		w.command(int(wParam & 0xFFFF))
		return 0
	case wmTray:
		switch lParam & 0xFFFF {
		case ninSelect, ninKeySelect, ninBalloonClick:
			w.show(true)
		case wmContextMenu:
			w.menu()
		}
		return 0
	case wmGetMinMaxInfo:
		var info minMaxInfo
		size := unsafe.Sizeof(info)
		win(pMoveMemory, unsafe.Pointer(&info), lParam, size)
		info.minTrack = point{w.px(420), w.px(320)}
		win(pMoveMemory, lParam, unsafe.Pointer(&info), size)
		return 0
	case wmCtlColorStatic:
		if color, ok := w.colorOf(lParam); ok {
			const colorWindow = 5
			win(pSetTextColor, wParam, color)
			// Not transparent: the log would draw its text over itself.
			win(pSetBkColor, wParam, win(pGetSysColor, colorWindow))
			return win(pGetSysColorBrush, colorWindow)
		}
	case w.taskbarCreated: // Explorer restarted
		w.iconShown = false
		w.tick()
		return 0
	}
	r := win(pDefWindowProc, hwnd, msg, wParam, lParam)
	return r
}

// colorOf is the text colour of a status line or the log.
func (w *window) colorOf(control uintptr) (uintptr, bool) {
	system := func(i uintptr) uintptr { c := win(pGetSysColor, i); return c }
	if control == w.logBox {
		return system(8), true // COLOR_WINDOWTEXT
	}
	for i := range w.labels {
		switch control {
		case w.labels[i]:
			return system(17), true // COLOR_GRAYTEXT
		case w.values[i]:
			if i < len(w.rows) && w.rows[i].Bad {
				return 0x2020C0, true // red, as BGR
			}
			return system(8), true
		}
	}
	return 0, false
}

func (w *window) layout() {
	var r rect
	win(pGetClientRect, w.hwnd, unsafe.Pointer(&r))
	move := func(h uintptr, x, y, width, height int32) {
		win(pMoveWindow, h, uintptr(x), uintptr(y), uintptr(max(width, 0)), uintptr(max(height, 0)), 1)
	}
	gap, line, label := w.px(12), w.px(20), w.px(84)
	y := gap
	for i := range w.labels {
		if i >= len(w.rows) {
			win(pShowWindow, w.labels[i], swHide)
			win(pShowWindow, w.values[i], swHide)
			continue
		}
		move(w.labels[i], gap, y, label, line)
		move(w.values[i], gap+label, y, r.right-2*gap-label, line)
		win(pShowWindow, w.labels[i], swShow)
		win(pShowWindow, w.values[i], swShow)
		y += line
	}
	y += gap / 2
	height, width := w.px(28), w.px(100)
	bottom := r.bottom - gap - height
	move(w.logBox, gap, y, r.right-2*gap, bottom-gap-y)
	for i, b := range w.buttons {
		x := gap + int32(i)*(width+gap/2)
		if i == len(w.buttons)-1 { // Quit, apart from the others
			x = r.right - gap - width
		}
		move(b, x, bottom, width, height)
	}
	const invalidate, erase, allChildren = 0x1, 0x4, 0x80
	win(pRedrawWindow, w.hwnd, 0, 0, invalidate|erase|allChildren)
}

func (w *window) visible() bool {
	v := win(pIsWindowVisible, w.hwnd)
	return v != 0
}

// show opens the window, on top when the user asked for it.
func (w *window) show(front bool) {
	if !front {
		win(pShowWindow, w.hwnd, swShowNoActivate)
	} else {
		win(pShowWindow, w.hwnd, swShow)
	}
	// Windows replaces the first ShowWindow by what the shortcut says.
	if small := win(pIsIconic, w.hwnd); small != 0 || !w.visible() {
		win(pShowWindow, w.hwnd, swRestore)
	}
	if front {
		win(pSetForegroundWindow, w.hwnd)
	}
	w.tick()
}

func (w *window) hide() {
	win(pShowWindow, w.hwnd, swHide)
	if !w.a.settings.get().HintShown {
		w.save(func(s *settings) { s.HintShown = true })
		w.notify(w.a.name, "Still running here. Click the icon to open it.")
	}
}

func (w *window) closeButton() {
	s := w.a.settings.get()
	if s.CloseToTray == nil {
		answer := w.ask("Keep it running in the tray when you close this window?\n\n"+
			"Yes: it keeps working in the background.\nNo: it quits.\n\n"+
			"You can change this later in the tray icon's menu.", mbYesNoCancel)
		if answer != idYes && answer != idNo {
			return
		}
		keep := answer == idYes
		w.save(func(s *settings) { s.CloseToTray, s.HintShown = &keep, true })
		s.CloseToTray = &keep
	}
	if *s.CloseToTray {
		w.hide()
	} else {
		w.quit()
	}
}

func (w *window) quit() {
	w.removeIcon()
	w.a.logf("%s quit", w.a.name)
	os.Exit(0)
}

func (w *window) save(edit func(*settings)) {
	if err := w.a.settings.change(edit); err != nil {
		w.a.logf("could not save the settings: %v", err)
	}
}

func (w *window) ask(text string, kind uintptr) uintptr {
	answer := win(pMessageBox, w.hwnd, text16(text), text16(w.a.name), kind|mbQuestion)
	return answer
}

// confirm is for the updater's goroutine.
func (w *window) confirm(question string) (yes bool) {
	w.now(func() { yes = w.ask(question, mbYesNo) == idYes })
	return yes
}

func (w *window) command(id int) {
	a := w.a
	switch id {
	case cmdOpen:
		w.show(true)
	case cmdTest:
		if a.test != nil {
			go a.test()
		}
	case cmdConfig:
		if r := win(pShellExecute, w.hwnd, 0, text16("notepad.exe"), text16(`"`+a.config+`"`), 0, swShow); r <= 32 {
			a.logf("could not open %s", a.config)
		}
	case cmdQuit:
		w.quit()
	case cmdCloseToTray:
		s := a.settings.get()
		on := s.CloseToTray == nil || !*s.CloseToTray
		w.save(func(s *settings) { s.CloseToTray = &on })
	case cmdStartup:
		if err := w.setStartup(!w.startup()); err != nil {
			a.logf("could not change Start with Windows: %v", err)
		}
	case cmdAutoUpdate:
		on := !a.settings.get().autoUpdate()
		w.save(func(s *settings) { s.AutoUpdate = &on })
		if on {
			a.updates.checkNow()
		} else {
			a.updates.say(false, "automatic updates are off")
		}
	case cmdCheckUpdate:
		a.updates.checkNow()
	}
	w.tick()
}

// ---------------------------------------------------------------- refresh

// tick brings the window and the tray icon up to date.
func (w *window) tick() {
	if w.away {
		return
	}
	rows, bad := w.a.status()
	if len(rows) > windowRows {
		rows = rows[:windowRows]
	}
	w.setIcon(bad, rows)
	if !w.visible() {
		return
	}
	old := w.rows
	w.rows = rows
	for i, r := range rows {
		if i < len(old) && old[i] == r {
			continue
		}
		win(pSetWindowText, w.labels[i], text16(r.Label))
		win(pSetWindowText, w.values[i], text16(r.Value))
		win(pInvalidateRect, w.values[i], 0, 1)
	}
	if len(rows) != len(old) {
		w.layout()
	}

	lines, count := w.a.log.since(w.logSeen)
	if len(lines) == 0 {
		return
	}
	w.logSeen = count
	text := strings.Join(lines, "\r\n") + "\r\n"
	if w.logSize += len(text); w.logSize > 200<<10 { // start again with what is kept
		all, _ := w.a.log.since(0)
		text = strings.Join(all, "\r\n") + "\r\n"
		w.logSize = len(text)
		win(pSetWindowText, w.logBox, text16(""))
	}
	win(pSendMessage, w.logBox, emSetSel, 1<<30, 1<<30)
	win(pSendMessage, w.logBox, emReplaceSel, 0, text16(text))
}

// ---------------------------------------------------------------- tray

const (
	nimAdd, nimModify, nimDelete, nimSetVersion = 0, 1, 2, 4
	nifMessage, nifIcon, nifTip, nifInfo        = 0x1, 0x2, 0x4, 0x10
	nifShowTip                                  = 0x80
)

func (w *window) tray(action uintptr, fill func(*notifyIcon)) bool {
	n := notifyIcon{hwnd: w.hwnd, id: 1}
	n.size = uint32(unsafe.Sizeof(n))
	if fill != nil {
		fill(&n)
	}
	ok := win(pShellNotifyIcon, action, unsafe.Pointer(&n))
	return ok != 0
}

// setIcon shows the icon, or changes it. It is called every second, so
// an icon Explorer wasn't ready for appears a little later.
func (w *window) setIcon(bad bool, rows []row) {
	tip := w.a.name + ": running"
	if bad {
		for _, r := range rows {
			if r.Bad {
				tip = w.a.name + "\n" + r.Label + ": " + r.Value
				break
			}
		}
	}
	if w.iconShown && bad == w.shownBad && tip == w.shownTip {
		return
	}
	fill := func(n *notifyIcon) {
		n.flags, n.callback, n.icon = nifMessage|nifIcon|nifTip|nifShowTip, wmTray, w.icon
		if bad && w.badIcon != 0 {
			n.icon = w.badIcon
		}
		put(n.tip[:], tip)
	}
	if !w.iconShown {
		if !w.tray(nimAdd, fill) {
			return
		}
		w.iconShown = true
		w.tray(nimSetVersion, func(n *notifyIcon) { n.version = 4 })
	} else {
		w.tray(nimModify, fill)
	}
	w.shownBad, w.shownTip = bad, tip
}

func (w *window) removeIcon() {
	w.tray(nimDelete, nil)
	w.iconShown = false
}

func (w *window) notify(title, text string) {
	w.tray(nimModify, func(n *notifyIcon) {
		n.flags = nifInfo
		put(n.infoTitle[:], title)
		put(n.info[:], text)
	})
}

func (w *window) menu() {
	menu := win(pCreatePopupMenu)
	defer win(pDestroyMenu, menu)
	item := func(id uintptr, text string, ticked bool) {
		var flags uintptr
		if ticked {
			flags = 0x8
		}
		win(pAppendMenu, menu, flags, id, text16(text))
	}
	line := func() { win(pAppendMenu, menu, 0x800, 0, 0) }
	s := w.a.settings.get()
	item(cmdOpen, "Open", false)
	item(cmdTest, "Send test", false)
	line()
	item(cmdCloseToTray, "X hides to tray", s.CloseToTray != nil && *s.CloseToTray)
	item(cmdStartup, "Start with Windows", w.startup())
	if w.a.updates != nil {
		item(cmdAutoUpdate, "Update automatically", s.autoUpdate())
		item(cmdCheckUpdate, "Check for updates", false)
	}
	line()
	item(cmdQuit, "Quit", false)

	var at point
	win(pGetCursorPos, unsafe.Pointer(&at))
	win(pSetForegroundWindow, w.hwnd) // or the menu stays open
	const returnCommand, rightButton = 0x100, 0x2
	id := win(pTrackPopupMenu, menu, returnCommand|rightButton, uintptr(at.x), uintptr(at.y), 0, w.hwnd, 0)
	win(pPostMessage, w.hwnd, 0, 0, 0)
	if id != 0 {
		w.command(int(id))
	}
}

// ---------------------------------------------------------------- start with Windows

// startupCommand is what the Run key gets; the entry only counts as ours
// when it starts this very copy.
func (w *window) startupCommand() string {
	exe, _ := os.Executable()
	parts := []string{syscall.EscapeArg(exe), "--tray"}
	for _, arg := range w.a.args {
		parts = append(parts, syscall.EscapeArg(arg))
	}
	return strings.Join(parts, " ")
}

const currentUser = 0x80000001

// A variable so the test doesn't touch the real one.
var runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func (w *window) startup() bool {
	var buf [1024]uint16
	size := uint32(unsafe.Sizeof(buf))
	const stringOnly = 0x2
	r := win(pRegGetValue, currentUser, text16(runKey), text16(w.a.id), stringOnly, 0,
		unsafe.Pointer(&buf[0]), unsafe.Pointer(&size))
	return r == 0 && strings.EqualFold(syscall.UTF16ToString(buf[:]), w.startupCommand())
}

func (w *window) setStartup(on bool) error {
	var r uintptr
	if on {
		value := syscall.StringToUTF16(w.startupCommand())
		const regSZ = 1
		r = win(pRegSetKeyValue, currentUser, text16(runKey), text16(w.a.id), regSZ,
			unsafe.Pointer(&value[0]), uintptr(2*len(value)))
	} else {
		r = win(pRegDeleteKeyValue, currentUser, text16(runKey), text16(w.a.id))
	}
	if r != 0 {
		return syscall.Errno(r)
	}
	return nil
}
