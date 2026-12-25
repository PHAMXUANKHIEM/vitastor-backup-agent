package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"
)

const (
	shadowFile     = "shadows.json"
	shadowBusy     = 9
	shadowAttempts = 6
	shadowWait     = 10 * time.Second
)

var shadowErrors = map[int64]string{
	1: "bị từ chối quyền", 3: "không tìm thấy ổ", 4: "ổ này không hỗ trợ VSS", 6: "không đủ chỗ cho bản chụp",
	7: "ổ đang bận", 8: "ổ đã có quá nhiều bản chụp", shadowBusy: "một bản chụp khác đang được tạo", 10: "Windows từ chối tạo bản chụp",
}

// openView makes one VSS snapshot per drive, so files that other programs hold open can be read and stay
// the same during the run. A drive without a snapshot is read as it is.
func openView(ctx context.Context, roots []string, stateDir string) *view {
	v := &view{devices: map[string]string{}, stateDir: stateDir}
	dropShadows(stateDir)
	var drives []string
	for _, root := range roots {
		if drive := driveOf(root); !slices.Contains(drives, drive) {
			drives = append(drives, drive)
		}
	}
	err := withWMI(func(service *ole.IDispatch) error {
		for _, drive := range drives {
			id, device, err := createShadow(ctx, service, drive)
			if id != "" {
				v.shadows = append(v.shadows, id)
				if err := writeJSON(filepath.Join(stateDir, shadowFile), v.shadows, 0o600); err != nil {
					log.Printf("Không ghi được danh sách bản chụp VSS: %v", err)
				}
			}
			if err != nil {
				v.failures = append(v.failures, drive+" "+err.Error())
				continue
			}
			v.devices[drive] = device
		}
		return nil
	})
	if err != nil {
		v.failures = append(v.failures, err.Error())
	}
	if len(v.failures) > 0 {
		log.Printf("Không tạo được bản chụp VSS, đọc trực tiếp trên ổ: %s", strings.Join(v.failures, "; "))
	}
	return v
}

func (v *view) close() {
	if len(v.shadows) > 0 {
		dropShadows(v.stateDir)
	}
}

// dropShadows deletes the snapshots this agent made, including those of a run that was cut short.
func dropShadows(stateDir string) {
	name, left := filepath.Join(stateDir, shadowFile), []string{}
	if err := readJSON(name, &left); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("Không đọc được danh sách bản chụp VSS: %v", err)
		}
		return
	}
	err := withWMI(func(service *ole.IDispatch) error {
		for len(left) > 0 {
			shadow, err := findShadow(service, left[0])
			if err == nil {
				_, err = oleutil.CallMethod(shadow, "Delete_")
				shadow.Release()
			}
			if err != nil && !missing(err) {
				return err
			}
			left = left[1:]
		}
		return nil
	})
	if err != nil {
		log.Printf("Chưa xoá được bản chụp VSS, sẽ thử lại ở lượt sau: %v", err)
		if err := writeJSON(name, left, 0o600); err != nil {
			log.Printf("Không ghi được danh sách bản chụp VSS: %v", err)
		}
		return
	}
	if err := os.Remove(name); err != nil {
		log.Printf("Không xoá được %s: %v", name, err)
	}
}

// missing reports WBEM_E_NOT_FOUND, which scripting objects return as the inner error of an exception.
func missing(err error) bool {
	const notFound = 0x80041002
	var failure *ole.OleError
	if !errors.As(err, &failure) {
		return false
	}
	var details ole.EXCEPINFO
	return uint32(failure.Code()) == notFound || errors.As(failure.SubError(), &details) && details.SCODE() == notFound
}

func withWMI(work func(*ole.IDispatch) error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED); err != nil {
		return err
	}
	defer ole.CoUninitialize()
	unknown, err := oleutil.CreateObject("WbemScripting.SWbemLocator")
	if err != nil {
		return err
	}
	defer unknown.Release()
	locator, err := unknown.QueryInterface(ole.IID_IDispatch)
	if err != nil {
		return err
	}
	defer locator.Release()
	connection, err := oleutil.CallMethod(locator, "ConnectServer", ".", `root\cimv2`)
	if err != nil {
		return err
	}
	service := connection.ToIDispatch()
	defer service.Release()
	return work(service)
}

func findShadow(service *ole.IDispatch, id string) (*ole.IDispatch, error) {
	shadow, err := oleutil.CallMethod(service, "Get", fmt.Sprintf("Win32_ShadowCopy.ID='%s'", id))
	if err != nil {
		return nil, err
	}
	return shadow.ToIDispatch(), nil
}

func createShadow(ctx context.Context, service *ole.IDispatch, drive string) (id, device string, err error) {
	for attempt := 1; ; attempt++ {
		code, created, err := requestShadow(service, drive+`\`)
		if err != nil {
			return "", "", err
		}
		if code == 0 {
			id = created
			break
		}
		if code != shadowBusy || attempt == shadowAttempts {
			reason, known := shadowErrors[code]
			if !known {
				reason = fmt.Sprintf("Windows báo mã %d", code)
			}
			return "", "", errors.New(reason)
		}
		sleep(ctx, shadowWait, nil)
		if ctx.Err() != nil {
			return "", "", context.Cause(ctx)
		}
	}
	shadow, err := findShadow(service, id)
	if err != nil {
		return id, "", err
	}
	defer shadow.Release()
	property, err := oleutil.GetProperty(shadow, "DeviceObject")
	if err != nil {
		return id, "", err
	}
	defer property.Clear()
	return id, strings.TrimPrefix(property.ToString(), `\\?\GLOBALROOT`), nil
}

func requestShadow(service *ole.IDispatch, volume string) (code int64, id string, err error) {
	var held []*ole.VARIANT
	defer func() {
		for _, value := range held {
			value.Clear()
		}
	}()
	step := func(value *ole.VARIANT, failure error) *ole.IDispatch {
		if err != nil {
			return nil
		}
		if err = failure; err != nil {
			return nil
		}
		held = append(held, value)
		return value.ToIDispatch()
	}
	class := step(oleutil.CallMethod(service, "Get", "Win32_ShadowCopy"))
	if err != nil {
		return 0, "", err
	}
	methods := step(oleutil.GetProperty(class, "Methods_"))
	if err != nil {
		return 0, "", err
	}
	method := step(oleutil.CallMethod(methods, "Item", "Create"))
	if err != nil {
		return 0, "", err
	}
	template := step(oleutil.GetProperty(method, "InParameters"))
	if err != nil {
		return 0, "", err
	}
	input := step(oleutil.CallMethod(template, "SpawnInstance_"))
	if err != nil {
		return 0, "", err
	}
	for name, value := range map[string]string{"Volume": volume, "Context": "ClientAccessible"} {
		if _, err = oleutil.PutProperty(input, name, value); err != nil {
			return 0, "", err
		}
	}
	output := step(oleutil.CallMethod(class, "ExecMethod_", "Create", input))
	if err != nil {
		return 0, "", err
	}
	result, err := oleutil.GetProperty(output, "ReturnValue")
	if err != nil || result.Val != 0 {
		return result.Val, "", err
	}
	created, err := oleutil.GetProperty(output, "ShadowID")
	if err != nil {
		return 0, "", err
	}
	defer created.Clear()
	return 0, created.ToString(), nil
}
