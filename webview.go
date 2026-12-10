//go:build windows
// +build windows

package webview2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"reflect"
	"runtime"
	"strconv"
	"sync"
	"unsafe"

	"github.com/jchv/go-webview2/internal/w32"
	"github.com/jchv/go-webview2/pkg/edge"

	"golang.org/x/sys/windows"
)

var (
	windowContext     = map[uintptr]interface{}{}
	windowContextSync sync.RWMutex

	// webviewsPerThread counts the live webviews of each UI thread so that
	// closing one window does not post WM_QUIT while another one still needs
	// the thread's message loop.
	webviewsPerThread   = map[uint32]int{}
	webviewsPerThreadMu sync.Mutex
)

func acquireThreadWebview(thread uint32) {
	webviewsPerThreadMu.Lock()
	webviewsPerThread[thread]++
	webviewsPerThreadMu.Unlock()
}

// releaseThreadWebview returns how many webviews are left on the thread.
func releaseThreadWebview(thread uint32) int {
	webviewsPerThreadMu.Lock()
	defer webviewsPerThreadMu.Unlock()
	if n := webviewsPerThread[thread] - 1; n > 0 {
		webviewsPerThread[thread] = n
		return n
	}
	delete(webviewsPerThread, thread)
	return 0
}

func getWindowContext(wnd uintptr) interface{} {
	windowContextSync.RLock()
	defer windowContextSync.RUnlock()
	return windowContext[wnd]
}

func setWindowContext(wnd uintptr, data interface{}) {
	windowContextSync.Lock()
	defer windowContextSync.Unlock()
	windowContext[wnd] = data
}

func deleteWindowContext(wnd uintptr) {
	windowContextSync.Lock()
	defer windowContextSync.Unlock()
	delete(windowContext, wnd)
}

var (
	// ErrRuntimeNotFound is returned when the WebView2 runtime is missing.
	ErrRuntimeNotFound = edge.ErrRuntimeNotFound

	// ErrWindowCreateFailed is returned when the window could not be created.
	ErrWindowCreateFailed = errors.New("webview2: window creation failed")
)

type browser interface {
	Embed(hwnd uintptr) error
	Resize()
	Navigate(url string)
	NavigateToString(htmlContent string)
	Reload()
	Init(script string)
	Eval(script string)
	NotifyParentWindowPositionChanged() error
	Focus()
	SetDefaultBackgroundColor(c edge.COREWEBVIEW2_COLOR) error
	GetDefaultBackgroundColor() (edge.COREWEBVIEW2_COLOR, error)
	PutIsVisible(visible bool) error
	Close()
}

type webview struct {
	hwnd                  uintptr
	mainthread            uintptr
	browser               browser
	autofocus             bool
	embedded              bool
	started               bool
	transparent           bool
	background            uintptr
	onClosing             func() bool
	onClosed              func()
	onNavigationCompleted func(error)
	onContentLoading      func()
	onError               func(error)
	maxsz                 w32.Point
	minsz                 w32.Point
	m                     sync.Mutex
	bindings              map[string]interface{}
	dispatchq             []func()
	readyCh               chan struct{}
	ready                 bool
	readyErr              error
	closed                bool
}

type WindowOptions struct {
	Title  string
	Width  uint
	Height uint
	IconId uint
	Center bool

	// StartHidden creates the window without showing it. Call Show when the
	// content is ready, for example from WebViewOptions.OnNavigationCompleted.
	StartHidden bool

	// Background is the window background brush (HBRUSH) used to erase the
	// client area. 0 leaves erasing to the default window procedure.
	Background uintptr

	// Transparent fills the window background with black and extends the DWM
	// frame over the whole window, so the WebView2 background shows through.
	// The WebView2 background is set to fully transparent unless
	// WebViewOptions.BackgroundColor says otherwise.
	Transparent bool

	// Owner is the window owner (hWndParent). Owned windows do not get a
	// taskbar button of their own.
	Owner uintptr

	// Style and ExStyle are passed to CreateWindowExW. Style 0 means
	// WS_OVERLAPPEDWINDOW and ExStyle 0 means no extended style.
	Style   uint32
	ExStyle uint32
}

type WebViewOptions struct {
	// Window embeds the WebView2 controller into an existing window instead
	// of creating one. The host owns that window: its creation, styles,
	// owner, visibility and message loop. The window must belong to the
	// thread that calls NewWithOptionsE.
	Window unsafe.Pointer
	Debug  bool

	// DataPath specifies the datapath for the WebView2 runtime to use for the
	// browser instance.
	DataPath string

	// BrowserExecutableFolder pins a specific WebView2 runtime installation.
	BrowserExecutableFolder string

	// AdditionalBrowserArguments is passed to the WebView2 browser process,
	// for example "--force-device-scale-factor=1".
	AdditionalBrowserArguments string

	// Language is the browser UI language, for example "zh-CN".
	Language string

	// AutoFocus will try to keep the WebView2 widget focused when the window
	// is focused.
	AutoFocus bool

	// BackgroundColor is the default WebView2 background color. A == 0 makes
	// it transparent. nil keeps the runtime default (white).
	BackgroundColor *edge.COREWEBVIEW2_COLOR

	// OnNavigationCompleted is called after every main frame navigation
	// completes; err is nil on success.
	OnNavigationCompleted func(err error)

	// OnContentLoading is called when a navigation starts loading content,
	// before its external resources finish. It is the earliest reliable point
	// to show a window whose page can already paint.
	OnContentLoading func()

	// OnClosing is called before the window closes. Returning false keeps
	// the window open.
	OnClosing func() bool

	// OnClosed is called once after the window is destroyed.
	OnClosed func()

	// OnError receives non-fatal errors.
	OnError func(error)

	// PerMonitorDPI makes the process per-monitor DPI aware (V2) before the
	// first window is created. It has no effect if the process already set a
	// DPI awareness.
	PerMonitorDPI bool

	// WindowOptions customizes the window that is created to embed the
	// WebView2 widget.
	WindowOptions WindowOptions
}

// New creates a new webview in a new window.
func New(debug bool) WebView { return NewWithOptions(WebViewOptions{Debug: debug}) }

// NewWindow creates a new webview, embedding it into window when it is not
// nil.
//
// Deprecated: Use NewWithOptions.
func NewWindow(debug bool, window unsafe.Pointer) WebView {
	return NewWithOptions(WebViewOptions{Debug: debug, Window: window})
}

// NewWithOptions creates a new webview using the provided options.
//
// It returns nil when creation fails and logs the error; use
// NewWithOptionsE to inspect the error.
func NewWithOptions(options WebViewOptions) WebView {
	w, err := NewWithOptionsE(options)
	if err != nil {
		log.Printf("webview2: %v", err)
		return nil
	}
	return w
}

// NewWithOptionsE creates a new webview using the provided options and returns
// the error that prevented it.
//
// The calling goroutine is locked to its OS thread (a WebView2 must be
// created, used and pumped on one thread with a single-threaded COM
// apartment) and stays locked, like any Win32 UI thread.
func NewWithOptionsE(options WebViewOptions) (WebView, error) {
	if err := edge.InitializeCOM(); err != nil {
		return nil, err
	}
	if options.PerMonitorDPI {
		enablePerMonitorDPI()
	}
	// WebView2's COM objects and the window message loop belong to the thread
	// that creates the webview. Package init only initialized the importing
	// goroutine, so callers that open windows on their own goroutine (several
	// windows in one process) need their own apartment and a pinned thread.
	runtime.LockOSThread()
	_, _, _ = w32.Ole32CoInitializeEx.Call(0, 2) // COINIT_APARTMENTTHREADED

	w := &webview{
		bindings:              map[string]interface{}{},
		autofocus:             options.AutoFocus,
		onClosing:             options.OnClosing,
		onClosed:              options.OnClosed,
		onNavigationCompleted: options.OnNavigationCompleted,
		onContentLoading:      options.OnContentLoading,
		onError:               options.OnError,
		readyCh:               make(chan struct{}),
	}

	background := options.BackgroundColor
	if background == nil && options.WindowOptions.Transparent {
		background = &edge.COREWEBVIEW2_COLOR{} // fully transparent
	}
	// Do not touch the process-wide WEBVIEW2_DEFAULT_BACKGROUND_COLOR here:
	// several windows share one process, and a transparent window must not
	// turn a later window (for example a reopened homepage) transparent. The
	// controller applies the instance background right after creation, and
	// StartHidden keeps the first frame off screen.

	chromium := edge.NewChromium()
	chromium.MessageCallback = w.msgcb
	chromium.DataPath = options.DataPath
	chromium.BrowserExecutableFolder = options.BrowserExecutableFolder
	chromium.AdditionalBrowserArguments = options.AdditionalBrowserArguments
	chromium.Language = options.Language
	chromium.BackgroundColor = background
	chromium.NavigationCompletedCallback = w.navigationCompleted
	chromium.ContentLoadingCallback = w.contentLoading
	chromium.ErrorCallback = w.reportError
	chromium.SetPermission(edge.CoreWebView2PermissionKindClipboardRead, edge.CoreWebView2PermissionStateAllow)

	w.browser = chromium
	w.mainthread, _, _ = w32.Kernel32GetCurrentThreadID.Call()

	// fail tears down what was created and releases the thread lock taken
	// above.
	fail := func(err error) (WebView, error) {
		w.discard()
		runtime.UnlockOSThread()
		return nil, err
	}

	if err := w.create(options); err != nil {
		return fail(err)
	}

	settings, err := chromium.GetSettings()
	if err != nil {
		return fail(err)
	}
	// disable context menu
	if err := settings.PutAreDefaultContextMenusEnabled(options.Debug); err != nil {
		return fail(err)
	}
	// disable developer tools
	if err := settings.PutAreDevToolsEnabled(options.Debug); err != nil {
		return fail(err)
	}

	acquireThreadWebview(uint32(w.mainthread))
	return w, nil
}

// discard tears down a window whose creation failed. It does not post
// WM_QUIT, so a failed creation does not stop a later message loop.
func (w *webview) discard() {
	if w.hwnd == 0 {
		return
	}
	// Suppress OnClosed and the WM_QUIT that WM_DESTROY would post.
	w.started = false
	if w.embedded {
		_, _, _ = w32.Comctl32RemoveWindowSubclass.Call(w.hwnd, subclassProcAddr, subclassID)
	} else {
		_, _, _ = w32.User32DestroyWindow.Call(w.hwnd)
	}
	deleteWindowContext(w.hwnd)
}

type rpcMessage struct {
	ID     int               `json:"id"`
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

func jsString(v interface{}) string { b, _ := json.Marshal(v); return string(b) }

func (w *webview) msgcb(msg string) {
	d := rpcMessage{}
	if err := json.Unmarshal([]byte(msg), &d); err != nil {
		log.Printf("invalid RPC message: %v", err)
		return
	}

	id := strconv.Itoa(d.ID)
	if res, err := w.callbinding(d); err != nil {
		w.Dispatch(func() {
			w.Eval("window._rpc[" + id + "].reject(" + jsString(err.Error()) + "); window._rpc[" + id + "] = undefined")
		})
	} else if b, err := json.Marshal(res); err != nil {
		w.Dispatch(func() {
			w.Eval("window._rpc[" + id + "].reject(" + jsString(err.Error()) + "); window._rpc[" + id + "] = undefined")
		})
	} else {
		w.Dispatch(func() {
			w.Eval("window._rpc[" + id + "].resolve(" + string(b) + "); window._rpc[" + id + "] = undefined")
		})
	}
}

func (w *webview) callbinding(d rpcMessage) (interface{}, error) {
	w.m.Lock()
	f, ok := w.bindings[d.Method]
	w.m.Unlock()
	if !ok {
		return nil, nil
	}

	v := reflect.ValueOf(f)
	isVariadic := v.Type().IsVariadic()
	numIn := v.Type().NumIn()
	if (isVariadic && len(d.Params) < numIn-1) || (!isVariadic && len(d.Params) != numIn) {
		return nil, errors.New("function arguments mismatch")
	}
	args := []reflect.Value{}
	for i := range d.Params {
		var arg reflect.Value
		if isVariadic && i >= numIn-1 {
			arg = reflect.New(v.Type().In(numIn - 1).Elem())
		} else {
			arg = reflect.New(v.Type().In(i))
		}
		if err := json.Unmarshal(d.Params[i], arg.Interface()); err != nil {
			return nil, err
		}
		args = append(args, arg.Elem())
	}

	errorType := reflect.TypeOf((*error)(nil)).Elem()
	res := v.Call(args)
	switch len(res) {
	case 0:
		// No results from the function, just return nil
		return nil, nil

	case 1:
		// One result may be a value, or an error
		if res[0].Type().Implements(errorType) {
			if res[0].Interface() != nil {
				return nil, res[0].Interface().(error)
			}
			return nil, nil
		}
		return res[0].Interface(), nil

	case 2:
		// Two results: first one is value, second is error
		if !res[1].Type().Implements(errorType) {
			return nil, errors.New("second return value must be an error")
		}
		if res[1].Interface() == nil {
			return res[0].Interface(), nil
		}
		return res[0].Interface(), res[1].Interface().(error)

	default:
		return nil, errors.New("unexpected number of return values")
	}
}

const subclassID = 1

var (
	subclassProcAddr uintptr
	wndProcAddr      uintptr
)

func init() {
	// Registering a callback more than once per process would leak into the
	// runtime's limited callback slots.
	wndProcAddr = windows.NewCallback(wndproc)
	subclassProcAddr = windows.NewCallback(subclassProc)
}

func wndproc(hwnd, msg, wp, lp uintptr) uintptr {
	if w, ok := getWindowContext(hwnd).(*webview); ok {
		if result, handled := w.handleMessage(hwnd, msg, wp, lp); handled {
			return result
		}
	}
	r, _, _ := w32.User32DefWindowProcW.Call(hwnd, msg, wp, lp)
	return r
}

// subclassProc receives the messages of a host window in embedded mode.
func subclassProc(hwnd, msg, wp, lp, id, data uintptr) uintptr {
	if w, ok := getWindowContext(hwnd).(*webview); ok {
		if result, handled := w.handleMessage(hwnd, msg, wp, lp); handled {
			return result
		}
	}
	r, _, _ := w32.Comctl32DefSubclassProc.Call(hwnd, msg, wp, lp)
	return r
}

// handleMessage processes a window message. handled reports whether the
// default window procedure must be skipped.
func (w *webview) handleMessage(hwnd, msg, wp, lp uintptr) (uintptr, bool) {
	switch msg {
	case w32.WMMove, w32.WMMoving:
		_ = w.browser.NotifyParentWindowPositionChanged()
	case w32.WMNCLButtonDown:
		_, _, _ = w32.User32SetFocus.Call(w.hwnd)
	case w32.WMSize:
		w.browser.Resize()
	case w32.WMActivate:
		if wp != w32.WAInactive && w.autofocus {
			w.browser.Focus()
		}
	case w32.WMEraseBkgnd:
		brush := w.background
		created := false
		if w.transparent {
			brush, _, _ = w32.Gdi32CreateSolidBrush.Call(0)
			created = true
		}
		if brush != 0 {
			var r w32.Rect
			_, _, _ = w32.User32GetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
			_, _, _ = w32.User32FillRect.Call(wp, uintptr(unsafe.Pointer(&r)), brush)
			if created {
				_, _, _ = w32.Gdi32DeleteObject.Call(brush)
			}
			return 1, true
		}
	case w32.WMClose:
		if w.onClosing != nil && !w.onClosing() {
			return 0, true
		}
		if w.embedded {
			// The host owns the window and decides what closing means.
			return 0, false
		}
		_, _, _ = w32.User32DestroyWindow.Call(hwnd)
		return 0, true
	case w32.WMDestroy:
		if w.started {
			w.fireClosed()
			// Keep the thread's message loop running for other webviews.
			if releaseThreadWebview(uint32(w.mainthread)) == 0 {
				w.Terminate()
			}
		}
	case w32.WMNCDestroy:
		if w.embedded {
			_, _, _ = w32.Comctl32RemoveWindowSubclass.Call(hwnd, subclassProcAddr, subclassID)
		}
		deleteWindowContext(hwnd)
	case w32.WMGetMinMaxInfo:
		lpmmi := (*w32.MinMaxInfo)(unsafe.Pointer(lp))
		if w.maxsz.X > 0 && w.maxsz.Y > 0 {
			lpmmi.PtMaxSize = w.maxsz
			lpmmi.PtMaxTrackSize = w.maxsz
		}
		if w.minsz.X > 0 && w.minsz.Y > 0 {
			lpmmi.PtMinTrackSize = w.minsz
		}
	case w32.WMDPICHanged:
		if !w.embedded && lp != 0 {
			r := (*w32.Rect)(unsafe.Pointer(lp))
			_, _, _ = w32.User32SetWindowPos.Call(hwnd, 0,
				uintptr(r.Left), uintptr(r.Top),
				uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top),
				w32.SWPNoZOrder|w32.SWPNoActivate)
			w.browser.Resize()
		}
	}
	return 0, false
}

func (w *webview) fireClosed() {
	w.m.Lock()
	if w.closed {
		w.m.Unlock()
		return
	}
	w.closed = true
	w.m.Unlock()
	if w.onClosed != nil {
		w.onClosed()
	}
}

func (w *webview) reportError(err error) {
	if err != nil && w.onError != nil {
		w.onError(err)
	}
}

func (w *webview) navigationCompleted(_ *edge.ICoreWebView2, args *edge.ICoreWebView2NavigationCompletedEventArgs) {
	var err error
	if success, e := args.GetIsSuccess(); e != nil {
		err = e
	} else if !success {
		if status, e := args.GetWebErrorStatus(); e == nil {
			err = status
		} else {
			err = e
		}
	}

	w.m.Lock()
	if !w.ready {
		w.ready = true
		w.readyErr = err
		close(w.readyCh)
	}
	w.m.Unlock()

	if w.onNavigationCompleted != nil {
		w.onNavigationCompleted(err)
	}
}

func (w *webview) contentLoading(_ *edge.ICoreWebView2) {
	if w.onContentLoading != nil {
		w.onContentLoading()
	}
}

func (w *webview) create(options WebViewOptions) error {
	if options.Window != nil {
		return w.embed(uintptr(options.Window))
	}

	opts := options.WindowOptions
	var hinstance windows.Handle
	_ = windows.GetModuleHandleEx(0, nil, &hinstance)

	var icon uintptr
	if opts.IconId == 0 {
		// load default icon
		icow, _, _ := w32.User32GetSystemMetrics.Call(w32.SystemMetricsCxIcon)
		icoh, _, _ := w32.User32GetSystemMetrics.Call(w32.SystemMetricsCyIcon)
		icon, _, _ = w32.User32LoadImageW.Call(uintptr(hinstance), 32512, icow, icoh, 0)
	} else {
		// load icon from resource
		icon, _, _ = w32.User32LoadImageW.Call(uintptr(hinstance), uintptr(opts.IconId), 1, 0, 0, w32.LR_DEFAULTSIZE|w32.LR_SHARED)
	}

	className, _ := windows.UTF16PtrFromString("webview")
	wc := w32.WndClassExW{
		CbSize:        uint32(unsafe.Sizeof(w32.WndClassExW{})),
		HInstance:     hinstance,
		LpszClassName: className,
		HIcon:         windows.Handle(icon),
		HIconSm:       windows.Handle(icon),
		LpfnWndProc:   wndProcAddr,
	}
	if r, _, err := w32.User32RegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		if errno, ok := err.(windows.Errno); !ok || errno != w32.ERRORClassAlreadyExists {
			return fmt.Errorf("%w: registering the window class: %v", ErrWindowCreateFailed, err)
		}
	}

	windowName, _ := windows.UTF16PtrFromString(opts.Title)

	windowWidth := opts.Width
	if windowWidth == 0 {
		windowWidth = 640
	}
	windowHeight := opts.Height
	if windowHeight == 0 {
		windowHeight = 480
	}

	var posX, posY uint
	if opts.Center {
		// get screen size
		screenWidth, _, _ := w32.User32GetSystemMetrics.Call(w32.SM_CXSCREEN)
		screenHeight, _, _ := w32.User32GetSystemMetrics.Call(w32.SM_CYSCREEN)
		// calculate window position
		posX = (uint(screenWidth) - windowWidth) / 2
		posY = (uint(screenHeight) - windowHeight) / 2
	} else {
		// use default position
		posX = w32.CW_USEDEFAULT
		posY = w32.CW_USEDEFAULT
	}

	style := opts.Style
	if style == 0 {
		style = w32.WSOverlappedWindow
	}

	var err error
	w.hwnd, _, err = w32.User32CreateWindowExW.Call(
		uintptr(opts.ExStyle),
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(windowName)),
		uintptr(style),
		uintptr(posX),
		uintptr(posY),
		uintptr(windowWidth),
		uintptr(windowHeight),
		opts.Owner,
		0,
		uintptr(hinstance),
		0,
	)
	if w.hwnd == 0 {
		return fmt.Errorf("%w: CreateWindowExW: %v", ErrWindowCreateFailed, err)
	}
	setWindowContext(w.hwnd, w)

	w.transparent = opts.Transparent
	w.background = opts.Background
	if opts.Transparent {
		margins := w32.Margins{Left: -1, Right: -1, Top: -1, Bottom: -1}
		_, _, _ = w32.DwmapiExtendFrameIntoClientArea.Call(w.hwnd, uintptr(unsafe.Pointer(&margins)))
	}

	if !opts.StartHidden {
		_, _, _ = w32.User32ShowWindow.Call(w.hwnd, w32.SWShow)
	}
	_, _, _ = w32.User32UpdateWindow.Call(w.hwnd)
	if w.autofocus {
		_, _, _ = w32.User32SetFocus.Call(w.hwnd)
	}

	if err := w.browser.Embed(w.hwnd); err != nil {
		return err
	}
	w.browser.Resize()
	if opts.StartHidden {
		// A hidden parent does not suspend rendering; hide the controller so
		// Show can resume it.
		_ = w.browser.PutIsVisible(false)
	}

	w.started = true
	return nil
}

func (w *webview) embed(hwnd uintptr) error {
	w.embedded = true
	w.hwnd = hwnd
	setWindowContext(hwnd, w)

	if r, _, err := w32.Comctl32SetWindowSubclass.Call(hwnd, subclassProcAddr, subclassID, 0); r == 0 {
		return fmt.Errorf("%w: SetWindowSubclass: %v", ErrWindowCreateFailed, err)
	}
	if err := w.browser.Embed(hwnd); err != nil {
		return err
	}
	w.browser.Resize()

	w.started = true
	return nil
}

func (w *webview) Destroy() {
	_, _, _ = w32.User32PostMessageW.Call(w.hwnd, w32.WMClose, 0, 0)
}

func (w *webview) Run() {
	var msg w32.Msg
	// Create this thread's message queue so Dispatch's PostThreadMessage is
	// never lost.
	_, _, _ = w32.User32PeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, 0)
	for {
		r, _, _ := w32.User32GetMessageW.Call(
			uintptr(unsafe.Pointer(&msg)),
			0,
			0,
			0,
		)
		if int32(r) == -1 || r == 0 {
			// -1 is an error and 0 is WM_QUIT.
			return
		}
		if msg.Message == w32.WMApp {
			w.m.Lock()
			q := append([]func(){}, w.dispatchq...)
			w.dispatchq = []func(){}
			w.m.Unlock()
			for _, v := range q {
				v()
			}
			continue
		}
		_, _, _ = w32.User32TranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = w32.User32DispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func (w *webview) Terminate() {
	// PostThreadMessage targets the UI thread's queue; PostQuitMessage would
	// target the calling thread instead.
	_, _, _ = w32.User32PostThreadMessageW.Call(w.mainthread, w32.WMQuit, 0, 0)
}

func (w *webview) Window() unsafe.Pointer {
	return unsafe.Pointer(w.hwnd)
}

func (w *webview) Show() {
	if w.embedded {
		return
	}
	_, _, _ = w32.User32ShowWindow.Call(w.hwnd, w32.SWShowNoActivate)
	// The controller does not resume rendering by itself when its parent was
	// hidden while the content loaded.
	_ = w.browser.PutIsVisible(true)
	_, _, _ = w32.User32UpdateWindow.Call(w.hwnd)
	w.browser.Resize()
}

func (w *webview) Hide() {
	if w.embedded {
		return
	}
	_ = w.browser.PutIsVisible(false)
	_, _, _ = w32.User32ShowWindow.Call(w.hwnd, w32.SWHide)
}

func (w *webview) WaitReady(ctx context.Context) error {
	select {
	case <-w.readyCh:
		w.m.Lock()
		err := w.readyErr
		w.m.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *webview) Navigate(url string) {
	w.browser.Navigate(url)
}

func (w *webview) SetHtml(html string) {
	w.browser.NavigateToString(html)
}

func (w *webview) Reload() {
	w.browser.Reload()
}

func (w *webview) SetTitle(title string) {
	_title, err := windows.UTF16FromString(title)
	if err != nil {
		_title, _ = windows.UTF16FromString("")
	}
	_, _, _ = w32.User32SetWindowTextW.Call(w.hwnd, uintptr(unsafe.Pointer(&_title[0])))
}

func (w *webview) SetSize(width int, height int, hints Hint) {
	index := w32.GWLStyle
	style := w32.GetWindowLong(w.hwnd, index)
	if hints == HintFixed {
		style &^= (w32.WSThickFrame | w32.WSMaximizeBox)
	} else {
		style |= (w32.WSThickFrame | w32.WSMaximizeBox)
	}
	w32.SetWindowLong(w.hwnd, index, style)

	if hints == HintMax {
		w.maxsz.X = int32(width)
		w.maxsz.Y = int32(height)
	} else if hints == HintMin {
		w.minsz.X = int32(width)
		w.minsz.Y = int32(height)
	} else {
		r := w32.Rect{}
		r.Left = 0
		r.Top = 0
		r.Right = int32(width)
		r.Bottom = int32(height)
		// Adjust for the window's actual style, not a hardcoded
		// WS_OVERLAPPEDWINDOW: popup windows have no frame to add.
		_, _, _ = w32.User32AdjustWindowRect.Call(uintptr(unsafe.Pointer(&r)), style, 0)
		_, _, _ = w32.User32SetWindowPos.Call(
			w.hwnd, 0, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top),
			w32.SWPNoZOrder|w32.SWPNoActivate|w32.SWPNoMove|w32.SWPFrameChanged)
		w.browser.Resize()
	}
}

func (w *webview) Init(js string) {
	w.browser.Init(js)
}

func (w *webview) Eval(js string) {
	w.browser.Eval(js)
}

func (w *webview) SetDefaultBackgroundColor(c edge.COREWEBVIEW2_COLOR) error {
	return w.browser.SetDefaultBackgroundColor(c)
}

func (w *webview) GetDefaultBackgroundColor() (edge.COREWEBVIEW2_COLOR, error) {
	return w.browser.GetDefaultBackgroundColor()
}

func (w *webview) Dispatch(f func()) {
	w.m.Lock()
	w.dispatchq = append(w.dispatchq, f)
	w.m.Unlock()
	_, _, _ = w32.User32PostThreadMessageW.Call(w.mainthread, w32.WMApp, 0, 0)
}

// Unbind removes a binding created with Bind, both in Go and in the page.
func (w *webview) Unbind(name string) {
	w.m.Lock()
	delete(w.bindings, name)
	w.m.Unlock()
	w.Eval("delete window[" + jsString(name) + "]")
}

func (w *webview) Bind(name string, f interface{}) error {
	v := reflect.ValueOf(f)
	if v.Kind() != reflect.Func {
		return errors.New("only functions can be bound")
	}
	if n := v.Type().NumOut(); n > 2 {
		return errors.New("function may only return a value or a value+error")
	}
	w.m.Lock()
	w.bindings[name] = f
	w.m.Unlock()

	w.Init("(function() { var name = " + jsString(name) + ";" + `
		var RPC = window._rpc = (window._rpc || {nextSeq: 1});
		window[name] = function() {
		  var seq = RPC.nextSeq++;
		  var promise = new Promise(function(resolve, reject) {
			RPC[seq] = {
			  resolve: resolve,
			  reject: reject,
			};
		  });
		  window.external.invoke(JSON.stringify({
			id: seq,
			method: name,
			params: Array.prototype.slice.call(arguments),
		  }));
		  return promise;
		}
	})()`)

	return nil
}

var dpiAwarenessOnce sync.Once

func enablePerMonitorDPI() {
	dpiAwarenessOnce.Do(func() {
		if err := w32.User32SetProcessDpiAwarenessContext.Find(); err != nil {
			return
		}
		// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 is (DPI_AWARENESS_CONTEXT)-4.
		_, _, _ = w32.User32SetProcessDpiAwarenessContext.Call(^uintptr(3))
	})
}
