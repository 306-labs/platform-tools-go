package usb

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The device interface class Google's USB driver registers for adb and
// fastboot. Stock adb and fastboot find devices by the same GUID.
var androidGUID = windows.GUID{Data1: 0xf72fe0d4, Data2: 0xcbcb, Data3: 0x407d,
	Data4: [8]byte{0x88, 0x14, 0x9e, 0xd6, 0x73, 0xd0, 0xdd, 0x6b}}

var (
	// DEVPKEY_Device_BusReportedDeviceDesc and DEVPKEY_Device_Parent.
	keyBusDesc = windows.DEVPROPKEY{FmtID: windows.DEVPROPGUID{Data1: 0x540b947e, Data2: 0x8b40, Data3: 0x45bc,
		Data4: [8]byte{0xa8, 0xa2, 0x6a, 0x0b, 0x89, 0x4c, 0xbd, 0xa2}}, PID: 4}
	keyParent = windows.DEVPROPKEY{FmtID: windows.DEVPROPGUID{Data1: 0x4340a6c5, Data2: 0x93fa, Data3: 0x4706,
		Data4: [8]byte{0x97, 0x2c, 0x7b, 0x64, 0x80, 0x08, 0xa5, 0xa7}}, PID: 8}
)

var (
	winusb                 = windows.NewLazySystemDLL("winusb.dll")
	procInitialize         = winusb.NewProc("WinUsb_Initialize")
	procFree               = winusb.NewProc("WinUsb_Free")
	procQueryInterfaceSets = winusb.NewProc("WinUsb_QueryInterfaceSettings")
	procQueryPipe          = winusb.NewProc("WinUsb_QueryPipe")
	procReadPipe           = winusb.NewProc("WinUsb_ReadPipe")
	procWritePipe          = winusb.NewProc("WinUsb_WritePipe")
	procAbortPipe          = winusb.NewProc("WinUsb_AbortPipe")
)

const pipeTypeBulk = 2

// WINUSB_PIPE_INFORMATION
type pipeInfo struct {
	pipeType  uint32
	id        uint8
	maxPacket uint16
	interval  uint8
}

func str(v any, _ error) string {
	s, _ := v.(string)
	return s
}

// serialOf takes the last element of a device instance ID. Windows invents
// one containing '&' for devices that report no serial number.
func serialOf(instance string) string {
	s := instance[strings.LastIndexByte(instance, '\\')+1:]
	if strings.ContainsRune(s, '&') {
		return ""
	}
	return s
}

// List returns attached interfaces speaking the given protocol. It reads the
// PnP database only and opens nothing, so it also sees devices that another
// program has open.
func List(protocol uint8) ([]Info, error) {
	set, err := windows.SetupDiGetClassDevsEx(&androidGUID, "", 0,
		windows.DIGCF_PRESENT|windows.DIGCF_DEVICEINTERFACE, 0, "")
	if err != nil {
		return nil, err
	}
	defer set.Close()

	want := fmt.Sprintf(`USB\CLASS_%02X&SUBCLASS_%02X&PROT_%02X`, classVendor, subclassADB, protocol)
	var out []Info
	for i := 0; ; i++ {
		data, err := windows.SetupDiEnumDeviceInfo(set, i)
		if err != nil {
			break
		}
		ids, _ := windows.SetupDiGetDeviceRegistryProperty(set, data, windows.SPDRP_COMPATIBLEIDS)
		list, _ := ids.([]string)
		match := false
		for _, id := range list {
			match = match || strings.EqualFold(id, want)
		}
		if !match {
			continue
		}
		instance, err := windows.SetupDiGetDeviceInstanceId(set, data)
		if err != nil {
			continue
		}
		paths, err := windows.CM_Get_Device_Interface_List(instance, &androidGUID, windows.CM_GET_DEVICE_INTERFACE_LIST_PRESENT)
		if err != nil || len(paths) == 0 {
			continue
		}
		// One interface of a composite device is its own node (…&MI_xx); the
		// serial number belongs to the parent.
		owner := instance
		if strings.Contains(strings.ToUpper(instance), "&MI_") {
			if parent := str(windows.SetupDiGetDeviceProperty(set, data, &keyParent)); parent != "" {
				owner = parent
			}
		}
		product := str(windows.SetupDiGetDeviceProperty(set, data, &keyBusDesc))
		if product == "" {
			product = str(windows.SetupDiGetDeviceRegistryProperty(set, data, windows.SPDRP_DEVICEDESC))
		}
		out = append(out, Info{
			Path:         instance,
			Serial:       serialOf(owner),
			Product:      product,
			Manufacturer: str(windows.SetupDiGetDeviceRegistryProperty(set, data, windows.SPDRP_MFG)),
			node:         paths[0],
		})
	}
	return out, nil
}

// Dev is a claimed interface. One reader and one writer may use it concurrently.
type Dev struct {
	Info
	file windows.Handle
	wh   uintptr

	// Held shared across every transfer so Close cannot free the handle under one.
	mu     sync.RWMutex
	closed bool
}

// The directive keeps pointers passed as uintptr alive and in place for the call.
//
//go:uintptrescapes
func call(p *windows.LazyProc, args ...uintptr) error {
	if err := p.Find(); err != nil {
		return err
	}
	if r, _, err := p.Call(args...); r == 0 {
		return err
	}
	return nil
}

func Open(info Info) (*Dev, error) {
	name, err := windows.UTF16PtrFromString(info.node)
	if err != nil || info.node == "" {
		return nil, errors.New("not a device returned by List")
	}
	// WinUSB requires the file to be opened for overlapped I/O.
	file, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED, 0)
	switch {
	case errors.Is(err, windows.ERROR_ACCESS_DENIED), errors.Is(err, windows.ERROR_SHARING_VIOLATION):
		return nil, ErrBusy
	case err != nil:
		return nil, err
	}
	d := &Dev{Info: info, file: file}
	if err := call(procInitialize, uintptr(file), uintptr(unsafe.Pointer(&d.wh))); err != nil {
		windows.CloseHandle(file)
		return nil, fmt.Errorf("WinUsb_Initialize: %w", err)
	}

	var desc [9]byte // USB_INTERFACE_DESCRIPTOR
	if err := call(procQueryInterfaceSets, d.wh, 0, uintptr(unsafe.Pointer(&desc))); err != nil {
		d.Close()
		return nil, fmt.Errorf("WinUsb_QueryInterfaceSettings: %w", err)
	}
	d.Iface = desc[2]
	haveIn, haveOut := false, false
	for i := 0; i < int(desc[4]); i++ {
		var pi pipeInfo
		if err := call(procQueryPipe, d.wh, 0, uintptr(i), uintptr(unsafe.Pointer(&pi))); err != nil {
			break
		}
		if pi.pipeType != pipeTypeBulk {
			continue
		}
		if pi.id&0x80 != 0 {
			d.EpIn, haveIn = pi.id, true
		} else {
			d.EpOut, haveOut = pi.id, true
			d.MaxPacket = int(pi.maxPacket)
		}
	}
	if !haveIn || !haveOut {
		d.Close()
		return nil, errors.New("interface has no bulk endpoint pair")
	}
	return d, nil
}

func gone(err error) error {
	for _, e := range []error{windows.ERROR_GEN_FAILURE, windows.ERROR_DEVICE_NOT_CONNECTED,
		windows.ERROR_BAD_COMMAND, windows.ERROR_OPERATION_ABORTED, windows.ERROR_INVALID_HANDLE} {
		if errors.Is(err, e) {
			return ErrDeviceGone
		}
	}
	return err
}

// transfer performs one synchronous bulk transfer of at most maxTransfer bytes.
func (d *Dev) transfer(ep uint8, p []byte) (int, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return 0, ErrDeviceGone
	}
	proc := procWritePipe
	if ep&0x80 != 0 {
		proc = procReadPipe
	}
	var n uint32
	err := call(proc, d.wh, uintptr(ep), uintptr(unsafe.Pointer(unsafe.SliceData(p))), uintptr(len(p)),
		uintptr(unsafe.Pointer(&n)), 0)
	if err != nil {
		return 0, gone(err)
	}
	return int(n), nil
}

// Close releases the interface, failing any transfer still in progress.
func (d *Dev) Close() error {
	// Aborting first is what lets the write lock below be taken.
	call(procAbortPipe, d.wh, uintptr(d.EpIn))
	call(procAbortPipe, d.wh, uintptr(d.EpOut))
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	call(procFree, d.wh)
	return windows.CloseHandle(d.file)
}
