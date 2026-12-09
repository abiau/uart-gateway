package factory

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"unsafe"

	"go.bug.st/serial"
	"go.bug.st/serial/enumerator"
	"golang.org/x/sys/windows"
)

func scanPorts() ([]portInfo, error) {
	names, err := serial.GetPortsList()
	if err != nil {
		return nil, err
	}
	details, _ := enumerator.GetDetailedPortsList() // 只讀裝置列舉，停用主動 USB 探測。
	byName := make(map[string]*enumerator.PortDetails, len(details))
	for _, info := range details {
		byName[info.Name] = info
	}
	ports := make([]portInfo, 0, len(names))
	for _, name := range names {
		if !comName.MatchString(name) {
			continue
		}
		p := portInfo{name: name, description: "序列埠"}
		if info := byName[name]; info != nil && info.IsUSB {
			p.usb, p.serial, p.description = true, info.SerialNumber, "USB-UART"
			if info.VID != "" && info.PID != "" {
				p.description += " " + info.VID + ":" + info.PID
			}
			if info.SerialNumber != "" {
				p.description += " / " + info.SerialNumber
			}
		}
		ports = append(ports, p)
	}
	slices.SortFunc(ports, func(a, b portInfo) int {
		x, _ := strconv.Atoi(a.name[3:])
		y, _ := strconv.Atoi(b.name[3:])
		return x - y
	})
	return ports, nil
}

// Windows COM 使用驅動程式的讀寫期限。
type windowsUART struct {
	handle  windows.Handle
	mu      sync.Mutex
	working sync.WaitGroup
	stopped bool
}

// RunServer runs the Windows console server until ctx is cancelled.
func RunServer(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runServer(ctx, args, os.Stdin, stdout, stderr, openUART)
}

func openUART(name string, baud int) (io.ReadWriteCloser, error) {
	if !comName.MatchString(name) {
		return nil, fmt.Errorf("無效 COM 埠 %q", name)
	}
	path, err := windows.UTF16PtrFromString(`\\.\` + name)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			_ = windows.CloseHandle(handle)
		}
	}()
	dcb := windows.DCB{DCBlength: uint32(unsafe.Sizeof(windows.DCB{}))}
	if err := windows.GetCommState(handle, &dcb); err != nil {
		return nil, err
	}
	// fBinary = 1。停用軟硬體 flow control，同時關閉 DTR 和 RTS。
	dcb.BaudRate, dcb.Flags, dcb.ByteSize, dcb.Parity, dcb.StopBits = uint32(baud), 1, 8, 0, 0
	if err := windows.SetCommState(handle, &dcb); err != nil {
		return nil, err
	}
	timeouts := windows.CommTimeouts{ReadIntervalTimeout: ^uint32(0), ReadTotalTimeoutMultiplier: ^uint32(0),
		ReadTotalTimeoutConstant: 100, WriteTotalTimeoutConstant: 1000}
	if err := windows.SetCommTimeouts(handle, &timeouts); err != nil {
		return nil, err
	}
	ready = true
	return &windowsUART{handle: handle}, nil
}

func (p *windowsUART) transfer(data []byte, write bool) (int, error) {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(event)
	request := windows.Overlapped{HEvent: event}
	var count uint32
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return 0, os.ErrClosed
	}
	p.working.Add(1)
	defer p.working.Done()
	if write {
		err = windows.WriteFile(p.handle, data, &count, &request)
	} else {
		err = windows.ReadFile(p.handle, data, &count, &request)
	}
	p.mu.Unlock()
	if err == windows.ERROR_IO_PENDING || (write && err == nil) {
		// 重疊寫入的 byte 數以完成結果為準，包括 WriteFile 立即完成的狀況。
		count = 0
		err = windows.GetOverlappedResult(p.handle, &request, &count, true)
	}
	runtime.KeepAlive(data)
	return int(count), err
}

func (p *windowsUART) Read(data []byte) (int, error) {
	n, err := p.transfer(data, false)
	if err != nil || n == 0 || n == len(data) {
		return n, err
	}
	// 取走首筆讀取期間已進入驅動程式的資料，每次最多填滿呼叫端緩衝區。
	var status windows.ComStat
	var faults uint32
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return n, os.ErrClosed
	}
	err = windows.ClearCommError(p.handle, &faults, &status)
	p.mu.Unlock()
	if err != nil || status.CBInQue == 0 {
		return n, err
	}
	end := n + int(min(uint32(len(data)-n), status.CBInQue))
	more, err := p.transfer(data[n:end], false)
	return n + more, err
}

func (p *windowsUART) Write(data []byte) (int, error) { return p.transfer(data, true) }

func (p *windowsUART) Close() error {
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return nil
	}
	p.stopped = true
	_ = windows.CancelIoEx(p.handle, nil)
	p.mu.Unlock()
	p.working.Wait()
	return windows.CloseHandle(p.handle)
}
