//go:build windows

package main

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

var (
	ole32   = syscall.NewLazyDLL("ole32.dll")
	shell32 = syscall.NewLazyDLL("shell32.dll")

	procCoInitializeEx              = ole32.NewProc("CoInitializeEx")
	procCoUninitialize              = ole32.NewProc("CoUninitialize")
	procCoCreateInstance            = ole32.NewProc("CoCreateInstance")
	procSHCreateItemFromParsingName = shell32.NewProc("SHCreateItemFromParsingName")

	clsidFileOperation = syscall.GUID{Data1: 0x3ad05575, Data2: 0x8857, Data3: 0x4850, Data4: [8]byte{0x92, 0x77, 0x11, 0xb8, 0x5b, 0xdb, 0x8e, 0x09}}
	iidFileOperation   = syscall.GUID{Data1: 0x947aab5f, Data2: 0x0a5c, Data3: 0x4c13, Data4: [8]byte{0xb4, 0xd6, 0x4b, 0xf7, 0x83, 0x6f, 0xc9, 0xf8}}
	iidShellItem       = syscall.GUID{Data1: 0x43826d1e, Data2: 0xe718, Data3: 0x42ee, Data4: [8]byte{0xbc, 0x55, 0xa1, 0xe2, 0x61, 0xc3, 0x7b, 0xfe}}
	iidUnknown         = syscall.GUID{Data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidProgressSink    = syscall.GUID{Data1: 0x04b0f1a7, Data2: 0x9490, Data3: 0x44bc, Data4: [8]byte{0x96, 0xe1, 0x42, 0x96, 0xa3, 0x12, 0x52, 0xe2}}
)

const (
	coinitApartmentThreaded = 0x2
	clsctxAll               = 0x17

	hrNoInterface = 0x80004002
	hrAbort       = 0x80004004

	// FOF_SILENT | FOF_NOCONFIRMATION | FOF_ALLOWUNDO | FOF_NOCONFIRMMKDIR | FOF_NOERRORUI
	// | FOFX_RECYCLEONDELETE | FOFX_EARLYFAILURE
	recycleFlags = 0x4 | 0x10 | 0x40 | 0x200 | 0x400 | 0x80000 | 0x100000

	// Set for the items that will be recycled, and not deleted permanently.
	tsfDeleteRecycleIfPossible = 0x80

	// Method positions in the IUnknown and IFileOperation vtables
	methodRelease                 = 2
	methodAdvise                  = 3
	methodSetOperationFlags       = 5
	methodDeleteItem              = 18
	methodPerformOperations       = 21
	methodGetAnyOperationsAborted = 22
)

var errNotRecyclable = errors.New("the Recycle Bin isn't available for this drive or item")

type comObject struct {
	vtable *[32]uintptr
}

// The directive keeps pointers passed as uintptr valid during the call.
//
//go:uintptrescapes
func (object *comObject) call(method int, args ...uintptr) error {
	result, _, _ := syscall.SyscallN(object.vtable[method], append([]uintptr{uintptr(unsafe.Pointer(object))}, args...)...)
	return hresult(result)
}

func (object *comObject) release() {
	syscall.SyscallN(object.vtable[methodRelease], uintptr(unsafe.Pointer(object)))
}

func hresult(result uintptr) error {
	if int32(result) >= 0 {
		return nil
	}

	code := uint32(result)
	if code == hrAbort {
		return errNotRecyclable
	}
	// Unwrap HRESULT_FROM_WIN32
	if code>>16 == 0x8007 {
		return syscall.Errno(code & 0xffff)
	}

	return fmt.Errorf("Windows error 0x%08X", code)
}

// recycleSink implements IFileOperationProgressSink. By default, Windows permanently deletes what it can't
// recycle (e.g. on a network drive) without a notice. This aborts the operation instead.
type recycleSink struct {
	vtable *[19]uintptr
}

var newRecycleSink = sync.OnceValue(func() *recycleSink {
	ok := func(count int) uintptr {
		switch count {
		case 1:
			return syscall.NewCallback(func(_ uintptr) uintptr { return 0 })
		case 2:
			return syscall.NewCallback(func(_, _ uintptr) uintptr { return 0 })
		case 3:
			return syscall.NewCallback(func(_, _, _ uintptr) uintptr { return 0 })
		case 4:
			return syscall.NewCallback(func(_, _, _, _ uintptr) uintptr { return 0 })
		case 5:
			return syscall.NewCallback(func(_, _, _, _, _ uintptr) uintptr { return 0 })
		case 6:
			return syscall.NewCallback(func(_, _, _, _, _, _ uintptr) uintptr { return 0 })
		case 7:
			return syscall.NewCallback(func(_, _, _, _, _, _, _ uintptr) uintptr { return 0 })
		default:
			return syscall.NewCallback(func(_, _, _, _, _, _, _, _ uintptr) uintptr { return 0 })
		}
	}

	queryInterface := syscall.NewCallback(func(this uintptr, iid *syscall.GUID, object *uintptr) uintptr {
		if *iid == iidUnknown || *iid == iidProgressSink {
			*object = this
			return 0
		}
		*object = 0
		return hrNoInterface
	})
	// The sink lives as long as the process, so it isn't reference counted.
	reference := syscall.NewCallback(func(_ uintptr) uintptr { return 1 })
	preDeleteItem := syscall.NewCallback(func(_, flags, _ uintptr) uintptr {
		if flags&tsfDeleteRecycleIfPossible == 0 {
			return hrAbort
		}
		return 0
	})

	return &recycleSink{vtable: &[19]uintptr{
		queryInterface, reference, reference,
		ok(1),         // StartOperations
		ok(2),         // FinishOperations
		ok(4),         // PreRenameItem
		ok(6),         // PostRenameItem
		ok(5),         // PreMoveItem
		ok(7),         // PostMoveItem
		ok(5),         // PreCopyItem
		ok(7),         // PostCopyItem
		preDeleteItem, // PreDeleteItem
		ok(5),         // PostDeleteItem
		ok(4),         // PreNewItem
		ok(8),         // PostNewItem
		ok(3),         // UpdateProgress
		ok(1),         // ResetTimer
		ok(1),         // PauseTimer
		ok(1),         // ResumeTimer
	}}
})

// moveToSystemTrash moves a file or a directory to the Recycle Bin. If that's not possible, it returns
// an error and leaves the item in place.
func moveToSystemTrash(path string) error {
	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}

	// COM is initialized per thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	result, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded)
	if err := hresult(result); err != nil {
		return fmt.Errorf("failed to initialize COM: %w", err)
	}
	defer procCoUninitialize.Call()

	var operation *comObject
	result, _, _ = procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidFileOperation)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidFileOperation)), uintptr(unsafe.Pointer(&operation)),
	)
	if err := hresult(result); err != nil {
		return fmt.Errorf("failed to access the Recycle Bin: %w", err)
	}
	defer operation.release()

	var item *comObject
	result, _, _ = procSHCreateItemFromParsingName.Call(
		uintptr(unsafe.Pointer(pathPtr)), 0,
		uintptr(unsafe.Pointer(&iidShellItem)), uintptr(unsafe.Pointer(&item)),
	)
	if err := hresult(result); err != nil {
		return fmt.Errorf("failed to recycle %s: %w", path, err)
	}
	defer item.release()

	if err := operation.call(methodSetOperationFlags, recycleFlags); err != nil {
		return fmt.Errorf("failed to recycle %s: %w", path, err)
	}

	var cookie uint32
	if err := operation.call(methodAdvise, uintptr(unsafe.Pointer(newRecycleSink())), uintptr(unsafe.Pointer(&cookie))); err != nil {
		return fmt.Errorf("failed to recycle %s: %w", path, err)
	}

	if err := operation.call(methodDeleteItem, uintptr(unsafe.Pointer(item)), 0); err != nil {
		return fmt.Errorf("failed to recycle %s: %w", path, err)
	}

	if err := operation.call(methodPerformOperations); err != nil {
		return fmt.Errorf("failed to recycle %s: %w", path, err)
	}

	var aborted int32
	if err := operation.call(methodGetAnyOperationsAborted, uintptr(unsafe.Pointer(&aborted))); err != nil {
		return fmt.Errorf("failed to recycle %s: %w", path, err)
	}
	if aborted != 0 {
		return fmt.Errorf("failed to recycle %s: %w", path, errNotRecyclable)
	}

	return nil
}
