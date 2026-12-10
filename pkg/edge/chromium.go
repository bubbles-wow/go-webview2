//go:build windows
// +build windows

package edge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"unsafe"

	"github.com/jchv/go-webview2/internal/w32"
	"github.com/jchv/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
)

// ErrRuntimeNotFound is returned when the WebView2 runtime is not installed.
var ErrRuntimeNotFound = errors.New("webview2: WebView2 runtime not found")

const (
	initPending uintptr = iota
	initDone
	initFailed
)

type Chromium struct {
	hwnd                  uintptr
	focusOnInit           bool
	controller            *ICoreWebView2Controller
	controller2           *ICoreWebView2Controller2
	webview               *ICoreWebView2
	inited                uintptr
	initErr               error
	envCompleted          *iCoreWebView2CreateCoreWebView2EnvironmentCompletedHandler
	controllerCompleted   *iCoreWebView2CreateCoreWebView2ControllerCompletedHandler
	webMessageReceived    *iCoreWebView2WebMessageReceivedEventHandler
	permissionRequested   *iCoreWebView2PermissionRequestedEventHandler
	webResourceRequested  *iCoreWebView2WebResourceRequestedEventHandler
	acceleratorKeyPressed *ICoreWebView2AcceleratorKeyPressedEventHandler
	navigationCompleted   *ICoreWebView2NavigationCompletedEventHandler
	contentLoading        *ICoreWebView2ContentLoadingEventHandler

	environment *ICoreWebView2Environment

	// Settings
	DataPath                   string
	BrowserExecutableFolder    string
	AdditionalBrowserArguments string
	Language                   string

	// BackgroundColor is applied to the controller once it is created.
	// A nil value keeps the runtime default (white).
	BackgroundColor *COREWEBVIEW2_COLOR

	// EchoMessages posts received web messages back to the page.
	// It is off by default; the Bind bridge does not need it.
	EchoMessages bool

	// permissions
	permissions      map[CoreWebView2PermissionKind]CoreWebView2PermissionState
	globalPermission *CoreWebView2PermissionState

	// Callbacks
	MessageCallback              func(string)
	WebResourceRequestedCallback func(request *ICoreWebView2WebResourceRequest, args *ICoreWebView2WebResourceRequestedEventArgs)
	NavigationCompletedCallback  func(sender *ICoreWebView2, args *ICoreWebView2NavigationCompletedEventArgs)
	// ContentLoadingCallback fires when a navigation starts loading content,
	// before external resources finish (earlier than NavigationCompleted).
	ContentLoadingCallback func(sender *ICoreWebView2)
	AcceleratorKeyCallback func(uint) bool
	// ErrorCallback reports non-fatal errors; the library never terminates
	// the process on its own.
	ErrorCallback func(error)
}

func NewChromium() *Chromium {
	e := &Chromium{}
	/*
	 All these handlers are passed to native code through syscalls with 'uintptr(unsafe.Pointer(handler))' and we know
	 that a pointer to those will be kept in the native code. Furthermore these handlers als contain pointer to other Go
	 structs like the vtable.
	 This violates the unsafe.Pointer rule '(4) Conversion of a Pointer to a uintptr when calling syscall.Syscall.' because
	 theres no guarantee that Go doesn't move these objects.
	 AFAIK currently the Go runtime doesn't move HEAP objects, so we should be safe with these handlers. But they don't
	 guarantee it, because in the future Go might use a compacting GC.
	 There's a proposal to add a runtime.Pin function, to prevent moving pinned objects, which would allow to easily fix
	 this issue by just pinning the handlers. The https://go-review.googlesource.com/c/go/+/367296/ should land in Go 1.19.
	*/
	e.envCompleted = newICoreWebView2CreateCoreWebView2EnvironmentCompletedHandler(e)
	e.controllerCompleted = newICoreWebView2CreateCoreWebView2ControllerCompletedHandler(e)
	e.webMessageReceived = newICoreWebView2WebMessageReceivedEventHandler(e)
	e.permissionRequested = newICoreWebView2PermissionRequestedEventHandler(e)
	e.webResourceRequested = newICoreWebView2WebResourceRequestedEventHandler(e)
	e.acceleratorKeyPressed = newICoreWebView2AcceleratorKeyPressedEventHandler(e)
	e.navigationCompleted = newICoreWebView2NavigationCompletedEventHandler(e)
	e.contentLoading = newICoreWebView2ContentLoadingEventHandler(e)
	e.permissions = make(map[CoreWebView2PermissionKind]CoreWebView2PermissionState)

	return e
}

func (e *Chromium) Embed(hwnd uintptr) error {
	e.hwnd = hwnd

	dataPath := e.DataPath
	if dataPath == "" {
		currentExePath := make([]uint16, windows.MAX_PATH)
		_, err := windows.GetModuleFileName(windows.Handle(0), &currentExePath[0], windows.MAX_PATH)
		if err != nil {
			return err
		}
		currentExeName := filepath.Base(windows.UTF16ToString(currentExePath))
		dataPath = filepath.Join(os.Getenv("AppData"), currentExeName)
	}

	if e.BrowserExecutableFolder == "" {
		version, err := webviewloader.GetInstalledVersion()
		if err == nil && version == "" {
			return ErrRuntimeNotFound
		}
	}

	// These environment variables are read by the WebView2 runtime when the
	// environment is created, so they must be set before the call below.
	if e.AdditionalBrowserArguments != "" {
		_ = os.Setenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS", e.AdditionalBrowserArguments)
	}
	if e.Language != "" {
		_ = os.Setenv("WEBVIEW2_LANGUAGE", e.Language)
	}

	var browserExecutableFolder *uint16
	if e.BrowserExecutableFolder != "" {
		browserExecutableFolder = windows.StringToUTF16Ptr(e.BrowserExecutableFolder)
	}
	dataPathPtr := windows.StringToUTF16Ptr(dataPath)

	res, err := createCoreWebView2EnvironmentWithOptions(browserExecutableFolder, dataPathPtr, 0, e.envCompleted)
	runtime.KeepAlive(dataPathPtr)
	runtime.KeepAlive(browserExecutableFolder)
	if err != nil {
		return fmt.Errorf("webview2: calling WebView2Loader: %w", err)
	} else if res != 0 {
		if uint32(res)&0xFFFF == 2 { // ERROR_FILE_NOT_FOUND
			return ErrRuntimeNotFound
		}
		return fmt.Errorf("webview2: creating environment failed with HRESULT 0x%08X", uint32(res))
	}
	var msg w32.Msg
	for atomic.LoadUintptr(&e.inited) == initPending {
		r, _, _ := w32.User32GetMessageW.Call(
			uintptr(unsafe.Pointer(&msg)),
			0,
			0,
			0,
		)
		if int32(r) == -1 || r == 0 {
			break
		}
		_, _, _ = w32.User32TranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = w32.User32DispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
	if atomic.LoadUintptr(&e.inited) != initDone {
		if e.initErr != nil {
			return e.initErr
		}
		return errors.New("webview2: initialization was interrupted")
	}
	e.Init("window.external={invoke:s=>window.chrome.webview.postMessage(s)}")
	return nil
}

func (e *Chromium) Navigate(url string) {
	urlPtr := utf16Ptr(url)
	_, _, _ = e.webview.vtbl.Navigate.Call(
		uintptr(unsafe.Pointer(e.webview)),
		uintptr(unsafe.Pointer(urlPtr)),
	)
	runtime.KeepAlive(urlPtr)
}

func (e *Chromium) NavigateToString(htmlContent string) {
	htmlPtr := utf16Ptr(htmlContent)
	_, _, _ = e.webview.vtbl.NavigateToString.Call(
		uintptr(unsafe.Pointer(e.webview)),
		uintptr(unsafe.Pointer(htmlPtr)),
	)
	runtime.KeepAlive(htmlPtr)
}

func (e *Chromium) Init(script string) {
	scriptPtr := utf16Ptr(script)
	// The second parameter is an optional completion handler, not an
	// EventRegistrationToken; passing NULL is accepted and we never remove
	// the script.
	_, _, _ = e.webview.vtbl.AddScriptToExecuteOnDocumentCreated.Call(
		uintptr(unsafe.Pointer(e.webview)),
		uintptr(unsafe.Pointer(scriptPtr)),
		0,
	)
	runtime.KeepAlive(scriptPtr)
}

// utf16Ptr converts s to a NUL-terminated UTF-16 string. The caller must keep
// the result alive (runtime.KeepAlive) until the native call using it returns:
// converting the pointer to uintptr otherwise lets the GC collect it mid-call.
func utf16Ptr(s string) *uint16 {
	p, err := windows.UTF16PtrFromString(s)
	if err != nil {
		p, _ = windows.UTF16PtrFromString("")
	}
	return p
}

func (e *Chromium) Eval(script string) {
	_script, err := windows.UTF16PtrFromString(script)
	if err != nil {
		e.reportError(err)
		return
	}

	_, _, _ = e.webview.vtbl.ExecuteScript.Call(
		uintptr(unsafe.Pointer(e.webview)),
		uintptr(unsafe.Pointer(_script)),
		0,
	)
	runtime.KeepAlive(_script)
}

func (e *Chromium) Reload() {
	if e.webview == nil {
		return
	}
	_, _, _ = e.webview.vtbl.Reload.Call(uintptr(unsafe.Pointer(e.webview)))
}

func (e *Chromium) reportError(err error) {
	if err != nil && e.ErrorCallback != nil {
		e.ErrorCallback(err)
	}
}

// fail records a fatal initialization error and wakes the Embed loop.
func (e *Chromium) fail(err error) {
	if e.initErr == nil {
		e.initErr = err
	}
	atomic.StoreUintptr(&e.inited, initFailed)
}

func (e *Chromium) PutIsVisible(visible bool) error {
	if e.controller == nil {
		return errors.New("webview2: the controller is not created yet")
	}
	return e.controller.PutIsVisible(visible)
}

func (e *Chromium) QueryInterface(_, _ uintptr) uintptr {
	return 0
}

func (e *Chromium) AddRef() uintptr {
	return 1
}

func (e *Chromium) Release() uintptr {
	return 1
}

func (e *Chromium) EnvironmentCompleted(res uintptr, env *ICoreWebView2Environment) uintptr {
	if int64(res) < 0 {
		if uint32(res)&0xFFFF == 2 { // ERROR_FILE_NOT_FOUND
			e.fail(ErrRuntimeNotFound)
		} else {
			e.fail(fmt.Errorf("webview2: creating environment failed with HRESULT 0x%08X", uint32(res)))
		}
		return 0
	}
	_, _, _ = env.vtbl.AddRef.Call(uintptr(unsafe.Pointer(env)))
	e.environment = env

	hr, _, _ := env.vtbl.CreateCoreWebView2Controller.Call(
		uintptr(unsafe.Pointer(env)),
		e.hwnd,
		uintptr(unsafe.Pointer(e.controllerCompleted)),
	)
	if int64(hr) < 0 {
		e.fail(fmt.Errorf("webview2: creating controller failed with HRESULT 0x%08X", uint32(hr)))
	}
	return 0
}

func (e *Chromium) CreateCoreWebView2ControllerCompleted(res uintptr, controller *ICoreWebView2Controller) uintptr {
	if int64(res) < 0 || controller == nil {
		e.fail(fmt.Errorf("webview2: creating controller failed with HRESULT 0x%08X", uint32(res)))
		return 0
	}
	_, _, _ = controller.vtbl.AddRef.Call(uintptr(unsafe.Pointer(controller)))
	e.controller = controller

	var token _EventRegistrationToken
	hr, _, _ := controller.vtbl.GetCoreWebView2.Call(
		uintptr(unsafe.Pointer(controller)),
		uintptr(unsafe.Pointer(&e.webview)),
	)
	if int64(hr) < 0 || e.webview == nil {
		e.fail(fmt.Errorf("webview2: getting the WebView failed with HRESULT 0x%08X", uint32(hr)))
		return 0
	}
	_, _, _ = e.webview.vtbl.AddRef.Call(
		uintptr(unsafe.Pointer(e.webview)),
	)
	_, _, _ = e.webview.vtbl.AddWebMessageReceived.Call(
		uintptr(unsafe.Pointer(e.webview)),
		uintptr(unsafe.Pointer(e.webMessageReceived)),
		uintptr(unsafe.Pointer(&token)),
	)
	_, _, _ = e.webview.vtbl.AddPermissionRequested.Call(
		uintptr(unsafe.Pointer(e.webview)),
		uintptr(unsafe.Pointer(e.permissionRequested)),
		uintptr(unsafe.Pointer(&token)),
	)
	_, _, _ = e.webview.vtbl.AddWebResourceRequested.Call(
		uintptr(unsafe.Pointer(e.webview)),
		uintptr(unsafe.Pointer(e.webResourceRequested)),
		uintptr(unsafe.Pointer(&token)),
	)
	_, _, _ = e.webview.vtbl.AddNavigationCompleted.Call(
		uintptr(unsafe.Pointer(e.webview)),
		uintptr(unsafe.Pointer(e.navigationCompleted)),
		uintptr(unsafe.Pointer(&token)),
	)
	_, _, _ = e.webview.vtbl.AddContentLoading.Call(
		uintptr(unsafe.Pointer(e.webview)),
		uintptr(unsafe.Pointer(e.contentLoading)),
		uintptr(unsafe.Pointer(&token)),
	)

	_ = e.controller.AddAcceleratorKeyPressed(e.acceleratorKeyPressed, &token)

	// The controller2 interface is optional: it only exists on WebView2
	// runtimes that support background colors.
	e.controller2 = controller.GetICoreWebView2Controller2()
	if e.controller2 != nil && e.BackgroundColor != nil {
		if err := e.controller2.PutDefaultBackgroundColor(*e.BackgroundColor); err != nil {
			e.reportError(err)
		}
	}

	atomic.StoreUintptr(&e.inited, initDone)

	if e.focusOnInit {
		e.Focus()
	}

	return 0
}

func (e *Chromium) MessageReceived(sender *ICoreWebView2, args *iCoreWebView2WebMessageReceivedEventArgs) uintptr {
	var message *uint16
	_, _, _ = args.vtbl.TryGetWebMessageAsString.Call(
		uintptr(unsafe.Pointer(args)),
		uintptr(unsafe.Pointer(&message)),
	)
	if e.MessageCallback != nil {
		e.MessageCallback(w32.Utf16PtrToString(message))
	}
	if e.EchoMessages {
		_, _, _ = sender.vtbl.PostWebMessageAsString.Call(
			uintptr(unsafe.Pointer(sender)),
			uintptr(unsafe.Pointer(message)),
		)
	}
	windows.CoTaskMemFree(unsafe.Pointer(message))
	return 0
}

func (e *Chromium) SetPermission(kind CoreWebView2PermissionKind, state CoreWebView2PermissionState) {
	e.permissions[kind] = state
}

func (e *Chromium) SetGlobalPermission(state CoreWebView2PermissionState) {
	e.globalPermission = &state
}

func (e *Chromium) PermissionRequested(_ *ICoreWebView2, args *iCoreWebView2PermissionRequestedEventArgs) uintptr {
	var kind CoreWebView2PermissionKind
	hr, _, _ := args.vtbl.GetPermissionKind.Call(
		uintptr(unsafe.Pointer(args)),
		uintptr(unsafe.Pointer(&kind)),
	)
	if int64(hr) < 0 {
		e.reportError(fmt.Errorf("webview2: getting the permission kind failed with HRESULT 0x%08X", uint32(hr)))
		return 0
	}
	var result CoreWebView2PermissionState
	if e.globalPermission != nil {
		result = *e.globalPermission
	} else {
		var ok bool
		result, ok = e.permissions[kind]
		if !ok {
			result = CoreWebView2PermissionStateDefault
		}
	}
	_, _, _ = args.vtbl.PutState.Call(
		uintptr(unsafe.Pointer(args)),
		uintptr(result),
	)
	return 0
}

func (e *Chromium) WebResourceRequested(sender *ICoreWebView2, args *ICoreWebView2WebResourceRequestedEventArgs) uintptr {
	req, err := args.GetRequest()
	if err != nil {
		e.reportError(err)
		return 0
	}
	if e.WebResourceRequestedCallback != nil {
		e.WebResourceRequestedCallback(req, args)
	}
	return 0
}

func (e *Chromium) AddWebResourceRequestedFilter(filter string, ctx COREWEBVIEW2_WEB_RESOURCE_CONTEXT) error {
	return e.webview.AddWebResourceRequestedFilter(filter, ctx)
}

func (e *Chromium) Environment() *ICoreWebView2Environment {
	return e.environment
}

// AcceleratorKeyPressed is called when an accelerator key is pressed.
// If the AcceleratorKeyCallback method has been set, it will defer handling of the keypress
// to the callback. That callback returns a bool indicating if the event was handled.
func (e *Chromium) AcceleratorKeyPressed(sender *ICoreWebView2Controller, args *ICoreWebView2AcceleratorKeyPressedEventArgs) uintptr {
	if e.AcceleratorKeyCallback == nil {
		return 0
	}
	eventKind, _ := args.GetKeyEventKind()
	if eventKind == COREWEBVIEW2_KEY_EVENT_KIND_KEY_DOWN ||
		eventKind == COREWEBVIEW2_KEY_EVENT_KIND_SYSTEM_KEY_DOWN {
		virtualKey, _ := args.GetVirtualKey()
		status, _ := args.GetPhysicalKeyStatus()
		if !status.WasKeyDown {
			_ = args.PutHandled(e.AcceleratorKeyCallback(virtualKey))
			return 0
		}
	}
	_ = args.PutHandled(false)
	return 0
}

func (e *Chromium) GetSettings() (*ICoreWebViewSettings, error) {
	return e.webview.GetSettings()
}

func (e *Chromium) GetController() *ICoreWebView2Controller {
	return e.controller
}

func (e *Chromium) SetDefaultBackgroundColor(c COREWEBVIEW2_COLOR) error {
	if e.controller2 == nil {
		return errors.New("webview2: the controller does not support background colors")
	}
	return e.controller2.PutDefaultBackgroundColor(c)
}

func (e *Chromium) GetDefaultBackgroundColor() (COREWEBVIEW2_COLOR, error) {
	if e.controller2 == nil {
		return COREWEBVIEW2_COLOR{}, errors.New("webview2: the controller does not support background colors")
	}
	return e.controller2.GetDefaultBackgroundColor()
}

// Close closes the WebView2 controller, leaving the parent window alone.
func (e *Chromium) Close() {
	if e.controller != nil {
		_, _, _ = e.controller.vtbl.Close.Call(uintptr(unsafe.Pointer(e.controller)))
	}
}

func boolToInt(input bool) int {
	if input {
		return 1
	}
	return 0
}

func (e *Chromium) NavigationCompleted(sender *ICoreWebView2, args *ICoreWebView2NavigationCompletedEventArgs) uintptr {
	if e.NavigationCompletedCallback != nil {
		e.NavigationCompletedCallback(sender, args)
	}
	return 0
}

func (e *Chromium) ContentLoading(sender *ICoreWebView2) uintptr {
	if e.ContentLoadingCallback != nil {
		e.ContentLoadingCallback(sender)
	}
	return 0
}

func (e *Chromium) NotifyParentWindowPositionChanged() error {
	//It looks like the wndproc function is called before the controller initialization is complete.
	//Because of this the controller is nil
	if e.controller == nil {
		return nil
	}
	return e.controller.NotifyParentWindowPositionChanged()
}

func (e *Chromium) Focus() {
	if e.controller == nil {
		e.focusOnInit = true
		return
	}
	_ = e.controller.MoveFocus(COREWEBVIEW2_MOVE_FOCUS_REASON_PROGRAMMATIC)
}
