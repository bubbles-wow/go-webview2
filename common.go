package webview2

import (
	"context"
	"unsafe"

	"github.com/jchv/go-webview2/pkg/edge"
)

// Hint is used to configure window sizing and resizing behavior.
type Hint int

const (
	// HintNone specifies that width and height are default size
	HintNone Hint = iota

	// HintFixed specifies that window size can not be changed by a user
	HintFixed

	// HintMin specifies that width and height are minimum bounds
	HintMin

	// HintMax specifies that width and height are maximum bounds
	HintMax
)

// WebView is the interface for the webview.
type WebView interface {

	// Run runs the main loop until it's terminated. After this function exits -
	// you must destroy the webview.
	Run()

	// Terminate stops the main loop. It is safe to call this function from
	// a background thread.
	Terminate()

	// Dispatch posts a function to be executed on the main thread. You normally
	// do not need to call this function, unless you want to tweak the native
	// window.
	Dispatch(f func())

	// Destroy destroys a webview and closes the native window.
	Destroy()

	// Window returns a native window handle pointer. When using GTK backend the
	// pointer is GtkWindow pointer, when using Cocoa backend the pointer is
	// NSWindow pointer, when using Win32 backend the pointer is HWND pointer.
	Window() unsafe.Pointer

	// SetTitle updates the title of the native window. Must be called from the UI
	// thread.
	SetTitle(title string)

	// SetSize updates native window size. See Hint constants.
	SetSize(w int, h int, hint Hint)

	// Show shows the window without activating it. It does nothing when the
	// WebView2 is embedded into a host window.
	Show()

	// Hide hides the window, keeping the WebView2 content alive. It does
	// nothing when the WebView2 is embedded into a host window.
	Hide()

	// Navigate navigates webview to the given URL. URL may be a data URI, i.e.
	// "data:text/text,<html>...</html>". It is often ok not to url-encode it
	// properly, webview will re-encode it for you.
	Navigate(url string)

	// SetHtml sets the webview HTML directly.
	// The origin of the page is `about:blank`.
	SetHtml(html string)

	// Reload reloads the current page.
	Reload()

	// WaitReady waits until the first main frame navigation completed, or
	// until ctx is done. It returns the navigation error, if any.
	WaitReady(ctx context.Context) error

	// Init injects JavaScript code at the initialization of the new page. Every
	// time the webview will open a the new page - this initialization code will
	// be executed. It is guaranteed that code is executed before window.onload.
	Init(js string)

	// Eval evaluates arbitrary JavaScript code. Evaluation happens asynchronously,
	// also the result of the expression is ignored. Use RPC bindings if you want
	// to receive notifications about the results of the evaluation.
	Eval(js string)

	// Bind binds a callback function so that it will appear under the given name
	// as a global JavaScript function. Internally it uses webview_init().
	// The callback is invoked with the JSON decoded arguments of the JavaScript
	// call; it may return a value, a value and an error, or just an error.
	//
	// f must be a function
	// f must return either value and error or just error
	Bind(name string, f interface{}) error

	// Unbind removes a binding created with Bind, both in Go and in the page.
	Unbind(name string)

	// SetDefaultBackgroundColor sets the WebView2 background color. A == 0
	// makes it transparent.
	SetDefaultBackgroundColor(c edge.COREWEBVIEW2_COLOR) error

	// GetDefaultBackgroundColor returns the current WebView2 background color.
	GetDefaultBackgroundColor() (edge.COREWEBVIEW2_COLOR, error)
}
