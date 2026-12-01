package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

const (
	idCOM = 100 + iota
	idScan
	idStart
	idStop
	idRetry

	stationMessage = win.WM_APP + 1
	windowTitle    = "UART Gateway 工廠版"
)

type update struct {
	state string
	text  string
}

type stationWindow struct {
	hwnd, com, scan, start, stop, retry, uartText, sshText win.HWND
	base                                                   string
	settings                                               config
	ports                                                  []portInfo
	configured, closing, stopping                          bool
	cancel                                                 context.CancelFunc
	sshRetry                                               chan struct{}
	retryForSession                                        chan struct{}
	updates                                                chan update
}

var app stationWindow

func utf16(text string) *uint16 {
	value, _ := windows.UTF16PtrFromString(text)
	return value
}

func label(hwnd win.HWND, text string) {
	pointer := utf16(text)
	win.SendMessage(hwnd, win.WM_SETTEXT, 0, uintptr(unsafe.Pointer(pointer)))
	runtime.KeepAlive(pointer)
}

func (w *stationWindow) control(class, text string, id uintptr, flags uint32, x, y, width, height int32) win.HWND {
	handle := win.CreateWindowEx(0, utf16(class), utf16(text), win.WS_CHILD|win.WS_VISIBLE|flags,
		x, y, width, height, w.hwnd, win.HMENU(id), win.GetModuleHandle(nil), nil)
	win.SendMessage(handle, win.WM_SETFONT, uintptr(win.GetStockObject(win.DEFAULT_GUI_FONT)), 1)
	return handle
}

func (w *stationWindow) setup() {
	w.control("STATIC", "COM 埠", 0, 0, 20, 22, 65, 25)
	w.com = w.control("COMBOBOX", "", idCOM, win.WS_TABSTOP|win.WS_VSCROLL|win.CBS_DROPDOWNLIST, 88, 17, 379, 220)
	w.scan = w.control("BUTTON", "重新掃描", idScan, win.WS_TABSTOP, 478, 16, 94, 28)
	w.start = w.control("BUTTON", "啟動", idStart, win.WS_TABSTOP, 20, 62, 83, 29)
	w.stop = w.control("BUTTON", "停止", idStop, win.WS_TABSTOP, 113, 62, 83, 29)
	w.retry = w.control("BUTTON", "重連 SSH", idRetry, win.WS_TABSTOP, 206, 62, 94, 29)
	w.control("STATIC", "UART", 0, 0, 20, 112, 65, 24)
	w.uartText = w.control("STATIC", "尚未啟動", 0, 0, 88, 112, 484, 48)
	w.control("STATIC", "SSH", 0, 0, 20, 166, 65, 24)
	w.sshText = w.control("STATIC", "等待 Gateway 啟動", 0, 0, 88, 166, 484, 68)
	w.control("STATIC", "請保持視窗開啟。UART 紀錄存於 logs 資料夾。", 0, 0, 20, 251, 550, 22)
	settings, err := loadConfig(filepath.Join(w.base, "config.json"))
	if err != nil {
		label(w.uartText, "讀取 config.json 失敗 · "+err.Error())
		label(w.sshText, "請聯絡維護者核對設定")
		w.buttons()
		return
	}
	w.configured, w.settings = true, settings
	if !settings.SSH.Enabled {
		label(w.sshText, "依設定停用")
	}
	w.refresh()
	if w.selected() >= 0 {
		win.PostMessage(w.hwnd, win.WM_COMMAND, idStart, 0)
	}
}

func (w *stationWindow) selected() int {
	return int(int32(win.SendMessage(w.com, win.CB_GETCURSEL, 0, 0)))
}

func (w *stationWindow) refresh() {
	oldSelection := w.selected()
	var oldName string
	if oldSelection >= 0 && oldSelection < len(w.ports) {
		oldName = w.ports[oldSelection].name
	}
	ports, err := scanPorts()
	w.ports = ports
	win.SendMessage(w.com, win.CB_RESETCONTENT, 0, 0)
	if err != nil {
		label(w.uartText, "讀取 COM 埠失敗 · "+err.Error())
		w.buttons()
		return
	}
	selected := choosePort(ports, w.settings.UART)
	for i, p := range ports {
		text := utf16(p.name + " — " + p.description)
		win.SendMessage(w.com, win.CB_ADDSTRING, 0, uintptr(unsafe.Pointer(text)))
		runtime.KeepAlive(text)
		if p.name == oldName {
			selected = i
		}
	}
	if selected >= 0 {
		win.SendMessage(w.com, win.CB_SETCURSEL, uintptr(selected), 0)
		label(w.uartText, "選擇完成，可按啟動")
	} else if len(ports) == 0 {
		label(w.uartText, "找不到 COM 埠。接上 USB-UART 後按重新掃描。")
	} else {
		label(w.uartText, "請選擇 USB-UART 的 COM 埠，再按啟動。")
	}
	w.buttons()
}

func (w *stationWindow) buttons() {
	idle := w.configured && w.cancel == nil && !w.closing
	win.EnableWindow(w.com, idle)
	win.EnableWindow(w.scan, idle)
	win.EnableWindow(w.start, idle && w.selected() >= 0)
	win.EnableWindow(w.stop, w.cancel != nil && !w.stopping)
	win.EnableWindow(w.retry, w.sshRetry != nil && !w.stopping)
}

func (w *stationWindow) startStation() {
	selected := w.selected()
	if !w.configured || w.cancel != nil || w.closing || selected < 0 || selected >= len(w.ports) {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	port := w.ports[selected].name
	label(w.uartText, "正在開啟 "+port)
	if w.settings.SSH.Enabled {
		label(w.sshText, "等待 Gateway 啟動")
	}
	retry := make(chan struct{}, 1)
	w.buttons()
	go func() {
		report := func(state, text string) {
			w.updates <- update{state: state, text: text}
			win.PostMessage(w.hwnd, stationMessage, 0, 0)
		}
		runStation(ctx, w.base, w.settings, port, retry, report)
		report("done", "")
	}()
	w.retryForSession = retry
}

func (w *stationWindow) stopStation() {
	if w.cancel != nil && !w.stopping {
		w.stopping = true
		label(w.uartText, "正在停止 Gateway")
		w.cancel()
		w.buttons()
	}
}

func (w *stationWindow) onUpdate() {
	for {
		select {
		case message := <-w.updates:
			switch message.state {
			case "done":
				w.cancel()
				w.cancel, w.sshRetry, w.retryForSession = nil, nil, nil
				if w.stopping {
					label(w.uartText, "已停止")
					if w.settings.SSH.Enabled {
						label(w.sshText, "已停止")
					}
				}
				w.stopping = false
				if w.closing {
					win.DestroyWindow(w.hwnd)
					return
				}
			case "uart":
				if !w.stopping {
					label(w.uartText, message.text)
				}
			case "ssh":
				if !w.stopping {
					label(w.sshText, message.text)
				}
			case "retry":
				w.sshRetry = w.retryForSession
			}
		default:
			w.buttons()
			return
		}
	}
}

func runStation(ctx context.Context, base string, settings config, port string, retry <-chan struct{}, report func(string, string)) {
	listener, err := net.Listen("tcp4", localAddress)
	if err != nil {
		report("uart", "Gateway 本機埠啟用失敗 · "+err.Error())
		return
	}
	defer listener.Close()
	log, err := openLog(filepath.Join(base, "logs", "uart.ndjson"))
	if err != nil {
		report("uart", "無法寫入 UART 紀錄 · "+err.Error())
		return
	}
	uart, err := openUART(port, settings.UART.Baud)
	if err != nil {
		log.close()
		report("uart", fmt.Sprintf("無法開啟 %s。請確認轉接器已接上且未被占用。\n%v", port, err))
		return
	}
	g := startGateway(uart, listener, log, port, settings.UART.Baud, settings.UART.Newline)
	defer g.close()
	report("uart", fmt.Sprintf("%s 已開啟 · %d 8N1", port, settings.UART.Baud))
	var tunnel sync.WaitGroup
	if settings.SSH.Enabled {
		tunnel.Go(func() {
			for ctx.Err() == nil {
				maintainTunnel(ctx, settings.SSH, localAddress, func(text string) { report("ssh", text) })
				if ctx.Err() != nil {
					return
				}
				report("retry", "")
				select {
				case <-ctx.Done():
					return
				case <-retry:
				}
			}
		})
	}
	defer tunnel.Wait()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	var previous string
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			var issue string
			g.mu.Lock()
			if g.fault != nil {
				issue = "UART 故障 · " + g.fault.Error()
			} else if g.log.err != nil {
				issue = "UART 紀錄寫入失敗 · " + g.log.err.Error()
			}
			g.mu.Unlock()
			if issue != "" && issue != previous {
				previous = issue
				report("uart", issue)
			}
		}
	}
}

func windowProc(hwnd win.HWND, message uint32, wParam, lParam uintptr) uintptr {
	switch message {
	case win.WM_COMMAND:
		switch wParam & 0xffff {
		case idCOM:
			app.buttons()
		case idScan:
			if app.configured && app.cancel == nil {
				app.refresh()
			}
		case idStart:
			app.startStation()
		case idStop:
			app.stopStation()
		case idRetry:
			if app.sshRetry != nil && !app.stopping {
				app.sshRetry <- struct{}{}
				app.sshRetry = nil
				app.buttons()
			}
		}
		return 0
	case stationMessage:
		app.onUpdate()
		return 0
	case win.WM_CLOSE:
		app.closing = true
		if app.cancel == nil {
			win.DestroyWindow(hwnd)
		} else {
			app.stopStation()
		}
		return 0
	case win.WM_DESTROY:
		win.PostQuitMessage(0)
		return 0
	}
	return win.DefWindowProc(hwnd, message, wParam, lParam)
}

func main() {
	runtime.LockOSThread()
	path, err := os.Executable()
	if err != nil {
		win.MessageBox(0, utf16(err.Error()), utf16(windowTitle), win.MB_ICONERROR)
		return
	}
	app.base, app.updates = filepath.Dir(path), make(chan update, 32)
	instance := win.GetModuleHandle(nil)
	class := utf16("UARTGatewayFactoryWindow")
	cursor, _, _ := windows.NewLazySystemDLL("user32.dll").NewProc("LoadCursorW").Call(0, uintptr(win.IDC_ARROW))
	registration := win.WNDCLASSEX{CbSize: uint32(unsafe.Sizeof(win.WNDCLASSEX{})),
		LpfnWndProc: windows.NewCallback(windowProc), HInstance: instance, HbrBackground: win.COLOR_WINDOW + 1,
		HCursor: win.HCURSOR(cursor), LpszClassName: class}
	if win.RegisterClassEx(&registration) != 0 {
		app.hwnd = win.CreateWindowEx(0, class, utf16(windowTitle), win.WS_OVERLAPPED|win.WS_CAPTION|win.WS_SYSMENU|win.WS_MINIMIZEBOX,
			win.CW_USEDEFAULT, win.CW_USEDEFAULT, 610, 330, 0, 0, instance, nil)
	}
	if app.hwnd == 0 {
		win.MessageBox(0, utf16("無法建立 Gateway 視窗"), utf16(windowTitle), win.MB_ICONERROR)
		return
	}
	app.setup()
	win.ShowWindow(app.hwnd, win.SW_SHOWDEFAULT)
	var message win.MSG
	for win.GetMessage(&message, 0, 0, 0) > 0 {
		if !win.IsDialogMessage(app.hwnd, &message) {
			win.TranslateMessage(&message)
			win.DispatchMessage(&message)
		}
	}
}
