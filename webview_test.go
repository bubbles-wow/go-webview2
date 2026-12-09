//go:build windows
// +build windows

package webview2

import (
	"context"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2/internal/w32"
	"github.com/jchv/go-webview2/pkg/edge"

	"golang.org/x/sys/windows"
)

var (
	testUser32           = windows.NewLazySystemDLL("user32")
	testGdi32            = windows.NewLazySystemDLL("gdi32")
	procIsWindowVisible  = testUser32.NewProc("IsWindowVisible")
	procIsWindow         = testUser32.NewProc("IsWindow")
	procGetDesktopWindow = testUser32.NewProc("GetDesktopWindow")
	procGetWindowRect    = testUser32.NewProc("GetWindowRect")
	procSendMessage      = testUser32.NewProc("SendMessageW")
	procGetThreadDpiCtx  = testUser32.NewProc("GetThreadDpiAwarenessContext")
	procEqualDpiCtx      = testUser32.NewProc("AreDpiAwarenessContextsEqual")
	procGetDC            = testUser32.NewProc("GetDC")
	procReleaseDC        = testUser32.NewProc("ReleaseDC")
	procCreateCompatDC   = testGdi32.NewProc("CreateCompatibleDC")
	procCreateCompatBmp  = testGdi32.NewProc("CreateCompatibleBitmap")
	procSelectObject     = testGdi32.NewProc("SelectObject")
	procGetPixel         = testGdi32.NewProc("GetPixel")
	procDeleteObject     = testGdi32.NewProc("DeleteObject")
	procDeleteDC         = testGdi32.NewProc("DeleteDC")
)

const (
	testWSPopup        = 0x80000000
	testWSClipChildren = 0x02000000
	// Windows adds WS_CLIPSIBLINGS to every child-sibling window itself.
	testWSClipSiblings = 0x04000000
)

func isWindowVisible(hwnd uintptr) bool {
	r, _, _ := procIsWindowVisible.Call(hwnd)
	return r != 0
}

func isWindow(hwnd uintptr) bool {
	r, _, _ := procIsWindow.Call(hwnd)
	return r != 0
}

func windowRect(hwnd uintptr) w32.Rect {
	var r w32.Rect
	_, _, _ = procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	return r
}

// lockUIThread pins the test goroutine to one OS thread and initializes COM
// in single-threaded apartment mode, as WebView2 requires.
func lockUIThread(t *testing.T) {
	t.Helper()
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)

	r, _, _ := w32.Ole32CoInitializeEx.Call(0, 2 /* COINIT_APARTMENTTHREADED */)
	if int32(r) < 0 && r != 1 { // 1 is S_FALSE: already initialized
		t.Fatalf("CoInitializeEx failed: 0x%X", r)
	}
}

// pump dispatches window messages until done reports true or timeout expires.
func pump(t *testing.T, timeout time.Duration, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var msg w32.Msg
		r, _, _ := w32.User32PeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, w32.PMRemove)
		if r != 0 {
			if msg.Message == w32.WMQuit {
				continue
			}
			_, _, _ = w32.User32TranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
			_, _, _ = w32.User32DispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
		} else {
			time.Sleep(5 * time.Millisecond)
		}
		if done() {
			return
		}
	}
	t.Fatal("timed out waiting for the message loop condition")
}

// drainMessages removes queued messages, including the WM_QUIT posted when a
// window is destroyed, so it does not leak into the next test's message loop.
func drainMessages() {
	var msg w32.Msg
	for {
		r, _, _ := w32.User32PeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, w32.PMRemove)
		if r == 0 {
			return
		}
		if msg.Message == w32.WMQuit {
			continue
		}
		_, _, _ = w32.User32TranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = w32.User32DispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func testDataPath(t *testing.T) string {
	t.Helper()
	// Not removed afterwards: the WebView2 browser process keeps files open
	// until the test process exits.
	dir, err := os.MkdirTemp("", "webview2-test-")
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestCOMInitialization creates the COM apartment from a plain goroutine:
// no earlier test helper initialized it for this thread. Calling it twice must
// be a no-op.
func TestCOMInitialization(t *testing.T) {
	if err := edge.InitializeCOM(); err != nil {
		t.Fatalf("InitializeCOM: %v", err)
	}
	if err := edge.InitializeCOM(); err != nil {
		t.Fatalf("second InitializeCOM: %v", err)
	}
}

// TestPerMonitorDPI runs first: DPI awareness is process-wide and can only be
// set once.
func TestPerMonitorDPI(t *testing.T) {
	enablePerMonitorDPI()
	ctx, _, _ := procGetThreadDpiCtx.Call()
	// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 is (DPI_AWARENESS_CONTEXT)-4.
	equal, _, _ := procEqualDpiCtx.Call(ctx, ^uintptr(3))
	if equal == 0 {
		t.Fatalf("DPI awareness context = %#X, want PER_MONITOR_AWARE_V2", ctx)
	}
}

func TestWebViewLifecycle(t *testing.T) {
	lockUIThread(t)

	desktop, _, _ := procGetDesktopWindow.Call()
	ownerClass, _ := windows.UTF16PtrFromString("STATIC")
	ownerTitle, _ := windows.UTF16PtrFromString("owner")
	owner, _, _ := w32.User32CreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(ownerClass)),
		uintptr(unsafe.Pointer(ownerTitle)),
		testWSPopup,
		0, 0, 100, 100,
		desktop, 0, 0, 0,
	)
	if owner == 0 {
		t.Fatal("creating the owner window failed")
	}
	defer w32.User32DestroyWindow.Call(owner)
	var navCount, closed, closingAsked int32
	var allowClose int32
	var dpr float64

	w, err := NewWithOptionsE(WebViewOptions{
		DataPath:                   testDataPath(t),
		AdditionalBrowserArguments: "--force-device-scale-factor=1",
		WindowOptions: WindowOptions{
			Title:       "webview2 test",
			Width:       320,
			Height:      240,
			StartHidden: true,
			Style:       testWSPopup | testWSClipChildren,
			ExStyle:     w32.WSExToolWindow,
			Owner:       owner,
		},
		OnNavigationCompleted: func(err error) {
			if err != nil {
				t.Errorf("navigation failed: %v", err)
			}
			atomic.AddInt32(&navCount, 1)
		},
		OnClosing: func() bool {
			atomic.AddInt32(&closingAsked, 1)
			return atomic.LoadInt32(&allowClose) != 0
		},
		OnClosed: func() { atomic.StoreInt32(&closed, 1) },
	})
	if err != nil {
		t.Fatalf("NewWithOptionsE: %v", err)
	}
	hwnd := uintptr(w.Window())

	if isWindowVisible(hwnd) {
		t.Fatal("StartHidden window is visible")
	}
	if style := uint32(w32.GetWindowLong(hwnd, w32.GWLStyle)); style&^testWSClipSiblings != testWSPopup|testWSClipChildren {
		t.Fatalf("style = %#X, want %#X", style, uint32(testWSPopup|testWSClipChildren))
	}
	if ex := uint32(w32.GetWindowLong(hwnd, w32.GWLExStyle)); ex&w32.WSExToolWindow == 0 {
		t.Fatalf("exstyle = %#X, want WS_EX_TOOLWINDOW", ex)
	}
	if got := w32.GetWindowLong(hwnd, w32.GWLHWNDParent); got != owner {
		t.Fatalf("owner = %#X, want %#X", got, owner)
	}

	w.Show()
	if !isWindowVisible(hwnd) {
		t.Fatal("Show did not show the window")
	}
	w.Hide()
	if isWindowVisible(hwnd) {
		t.Fatal("Hide did not hide the window")
	}
	w.Show()

	// Popup windows have no frame: the outer size is the requested size.
	w.SetSize(400, 300, HintFixed)
	if r := windowRect(hwnd); r.Right-r.Left != 400 || r.Bottom-r.Top != 300 {
		t.Fatalf("window size = %dx%d, want 400x300", r.Right-r.Left, r.Bottom-r.Top)
	}
	if style := w32.GetWindowLong(hwnd, w32.GWLStyle); style&w32.WSThickFrame != 0 {
		t.Fatal("HintFixed did not remove WS_THICKFRAME")
	}

	red := edge.COREWEBVIEW2_COLOR{A: 0xFF, R: 0xFF}
	if err := w.SetDefaultBackgroundColor(red); err != nil {
		t.Fatalf("SetDefaultBackgroundColor: %v", err)
	}
	got, err := w.GetDefaultBackgroundColor()
	if err != nil {
		t.Fatalf("GetDefaultBackgroundColor: %v", err)
	}
	if got != red {
		t.Fatalf("background = %+v, want %+v", got, red)
	}

	// WaitReady must honor the context when no navigation happened yet.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	err = w.WaitReady(ctx)
	cancel()
	if err != context.DeadlineExceeded {
		t.Fatalf("WaitReady without navigation = %v, want context.DeadlineExceeded", err)
	}

	if err := w.Bind("reportDPR", func(v float64) { dpr = v }); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	var bindingType string
	if err := w.Bind("reportType", func(s string) { bindingType = s }); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if err := w.Bind("tempBinding", func() {}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	w.SetHtml(`<html><body>hello</body></html>`)
	pump(t, 10*time.Second, func() bool { return atomic.LoadInt32(&navCount) == 1 })

	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	if err := w.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady after navigation: %v", err)
	}
	cancel()

	// AdditionalBrowserArguments forced the device scale factor to 1.
	w.Eval("reportDPR(window.devicePixelRatio)")
	pump(t, 5*time.Second, func() bool { return dpr != 0 })
	if dpr != 1 {
		t.Fatalf("devicePixelRatio = %v, want 1", dpr)
	}

	w.Unbind("tempBinding")
	w.Eval("reportType(typeof window.tempBinding)")
	pump(t, 5*time.Second, func() bool { return bindingType != "" })
	if bindingType != "undefined" {
		t.Fatalf("typeof window.tempBinding = %q after Unbind, want undefined", bindingType)
	}

	w.Reload()
	pump(t, 10*time.Second, func() bool { return atomic.LoadInt32(&navCount) == 2 })

	// Terminate from a background goroutine must stop Run.
	time.AfterFunc(100*time.Millisecond, w.Terminate)
	start := time.Now()
	w.Run()
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Run took %v to stop after Terminate", d)
	}

	// OnClosing returning false keeps the window open.
	w.Destroy()
	pump(t, 5*time.Second, func() bool { return atomic.LoadInt32(&closingAsked) == 1 })
	if !isWindow(hwnd) || atomic.LoadInt32(&closed) != 0 {
		t.Fatal("window was closed although OnClosing returned false")
	}

	// OnClosing returning true closes it and fires OnClosed once.
	atomic.StoreInt32(&allowClose, 1)
	w.Destroy()
	pump(t, 5*time.Second, func() bool { return atomic.LoadInt32(&closed) == 1 })
	if isWindow(hwnd) {
		t.Fatal("window still exists after close")
	}
	drainMessages()
}

func TestEmbeddedWindow(t *testing.T) {
	lockUIThread(t)

	var hinstance windows.Handle
	_ = windows.GetModuleHandleEx(0, nil, &hinstance)
	className, _ := windows.UTF16PtrFromString("STATIC")
	title, _ := windows.UTF16PtrFromString("host")
	host, _, _ := w32.User32CreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(title)),
		testWSPopup|testWSClipChildren,
		0, 0, 300, 200,
		0, 0,
		uintptr(hinstance),
		0,
	)
	if host == 0 {
		t.Fatal("CreateWindowExW for the host window failed")
	}
	defer w32.User32DestroyWindow.Call(host)

	var closed int32
	w, err := NewWithOptionsE(WebViewOptions{
		Window:   unsafe.Pointer(host),
		DataPath: testDataPath(t),
		OnClosed: func() { atomic.StoreInt32(&closed, 1) },
	})
	if err != nil {
		t.Fatalf("NewWithOptionsE: %v", err)
	}
	if got := uintptr(w.Window()); got != host {
		t.Fatalf("Window() = %#X, want the host window %#X", got, host)
	}
	// Show/Hide are no-ops in embedded mode: the host controls visibility.
	w.Show()
	if isWindowVisible(host) {
		t.Fatal("Show showed the host window")
	}

	// Resizing the host must resize the WebView2 content, not crash.
	_, _, _ = w32.User32SetWindowPos.Call(host, 0, 0, 0, 400, 300,
		w32.SWPNoZOrder|w32.SWPNoActivate|w32.SWPNoMove)

	w.Destroy() // posts WM_CLOSE to the host
	pump(t, 5*time.Second, func() bool { return atomic.LoadInt32(&closed) == 1 })
	drainMessages()
}

// TestMultipleWebviewsShareTheMessageLoop checks that closing one webview on a
// thread keeps the loop alive for the others, and that the last one posts
// WM_QUIT.
func TestMultipleWebviewsShareTheMessageLoop(t *testing.T) {
	lockUIThread(t)

	var aClosed, bClosed int32
	a, err := NewWithOptionsE(WebViewOptions{
		DataPath:      testDataPath(t),
		WindowOptions: WindowOptions{StartHidden: true},
		OnClosed:      func() { atomic.StoreInt32(&aClosed, 1) },
	})
	if err != nil {
		t.Fatalf("creating the first webview: %v", err)
	}
	b, err := NewWithOptionsE(WebViewOptions{
		DataPath:      testDataPath(t),
		WindowOptions: WindowOptions{StartHidden: true},
		OnClosed:      func() { atomic.StoreInt32(&bClosed, 1) },
	})
	if err != nil {
		t.Fatalf("creating the second webview: %v", err)
	}

	hasQuit := func() bool {
		var msg w32.Msg
		r, _, _ := w32.User32PeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, w32.WMQuit, w32.WMQuit, 0)
		return r != 0
	}

	quitSeen := false
	pumpKeepingQuit := func(done func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var msg w32.Msg
			r, _, _ := w32.User32PeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, w32.PMRemove)
			if r != 0 {
				if msg.Message == w32.WMQuit {
					quitSeen = true
					continue
				}
				_, _, _ = w32.User32TranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
				_, _, _ = w32.User32DispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
			} else {
				time.Sleep(5 * time.Millisecond)
			}
			if done() {
				return
			}
		}
		t.Fatal("timed out waiting for the message loop")
	}

	a.Destroy()
	pumpKeepingQuit(func() bool { return atomic.LoadInt32(&aClosed) == 1 })
	if quitSeen || hasQuit() {
		t.Fatal("WM_QUIT was posted while another webview still needs the message loop")
	}

	b.Destroy()
	pumpKeepingQuit(func() bool { return atomic.LoadInt32(&bClosed) == 1 })
	if !quitSeen && !hasQuit() {
		t.Fatal("WM_QUIT was not posted after the last webview closed")
	}
}

func TestTransparentBackground(t *testing.T) {
	lockUIThread(t)

	w, err := NewWithOptionsE(WebViewOptions{
		DataPath: testDataPath(t),
		WindowOptions: WindowOptions{
			StartHidden: true,
			Transparent: true,
		},
	})
	if err != nil {
		t.Fatalf("NewWithOptionsE: %v", err)
	}
	hwnd := uintptr(w.Window())

	got, err := w.GetDefaultBackgroundColor()
	if err != nil {
		t.Fatalf("GetDefaultBackgroundColor: %v", err)
	}
	if got != (edge.COREWEBVIEW2_COLOR{}) {
		t.Fatalf("background = %+v, want fully transparent", got)
	}

	// The window erases its background to black so DWM can composite the
	// transparent WebView2 over the desktop.
	screen, _, _ := procGetDC.Call(0)
	if screen == 0 {
		t.Fatal("GetDC failed")
	}
	defer procReleaseDC.Call(0, screen)
	dc, _, _ := procCreateCompatDC.Call(screen)
	bmp, _, _ := procCreateCompatBmp.Call(screen, 10, 10)
	old, _, _ := procSelectObject.Call(dc, bmp)
	defer func() {
		procSelectObject.Call(dc, old)
		procDeleteObject.Call(bmp)
		procDeleteDC.Call(dc)
	}()

	if r, _, _ := procSendMessage.Call(hwnd, w32.WMEraseBkgnd, dc, 0); r != 1 {
		t.Fatalf("WM_ERASEBKGND = %d, want 1", r)
	}
	if px, _, _ := procGetPixel.Call(dc, 5, 5); px != 0 {
		t.Fatalf("background pixel = %#X, want black", px)
	}
}

func TestWebErrorStatusError(t *testing.T) {
	err := edge.COREWEBVIEW2_WEB_ERROR_STATUS_ERROR_HOST_NAME_NOT_RESOLVED
	if got := err.Error(); got == "" {
		t.Fatal("empty error string")
	}
}
