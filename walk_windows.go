package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Reparse tags that point to another path, and tags of objects that hold no file content.
const (
	tagMountPoint  = 0xA0000003
	tagSymlink     = 0xA000000C
	tagAppLink     = 0x8000001B
	tagUnixSocket  = 0x80000023
	tagLinuxFifo   = 0x80000024
	tagLinuxChar   = 0x80000025
	tagLinuxBlock  = 0x80000026
	tagLinuxLink   = 0xA000001D
	tagCloud       = 0x9000001A
	tagCloudFamily = 0xFFFF0FFF
	maxReparseData = 16 << 10
)

var (
	errLink    = errors.New("là liên kết, agent không đi theo liên kết")
	errCloud   = errors.New("nội dung chỉ có trên cloud. Tải file về máy hoặc loại trừ file này")
	errChanged = errors.New("file bị thay trong lúc mở")
)

// view is what the walker reads: a snapshot of each drive that Windows could make one of, else the live drive.
type view struct {
	devices  map[string]string
	shadows  []string
	stateDir string
	failures []string
}

func (v *view) failure() string {
	if len(v.failures) == 0 {
		return ""
	}
	return ". Không đọc được file đang mở vì không tạo được bản chụp VSS: " + strings.Join(v.failures, "; ")
}

func driveOf(root string) string { return root[1:min(3, len(root))] }

func (v *view) top(root string) (*os.File, []string, error) {
	drive := driveOf(root)
	device, found := v.devices[drive]
	if !found {
		device = `\??\` + drive
	}
	dir, err := openAt(0, device+`\`, windows.FILE_GENERIC_READ, windows.FILE_DIRECTORY_FILE)
	if err != nil {
		return nil, nil, err
	}
	rest := strings.TrimPrefix(root[1+len(drive):], "/")
	if rest == "" {
		return dir, nil, nil
	}
	return dir, strings.Split(rest, "/"), nil
}

func (v *view) virtual(*os.File, os.FileInfo) (bool, error) { return false, nil }

// systemFile names what Windows keeps for itself at the top of a drive: memory images and the snapshot store.
func systemFile(name string) bool {
	if strings.Count(name, "/") != 2 {
		return false
	}
	switch fold(name[strings.LastIndex(name, "/")+1:]) {
	case "pagefile.sys", "swapfile.sys", "hiberfil.sys", "dumpstack.log.tmp", "system volume information":
		return true
	}
	return false
}

func fold(name string) string { return strings.ToLower(name) }

// openAt opens a name below a directory handle, so no other part of the path is resolved again. The
// backup intent lets the service read files whose permissions leave it out.
func openAt(dir windows.Handle, name string, access, options uint32) (*os.File, error) {
	text, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, err
	}
	attributes := windows.OBJECT_ATTRIBUTES{RootDirectory: dir, ObjectName: text, Attributes: windows.OBJ_CASE_INSENSITIVE}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	var handle windows.Handle
	var status windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(&handle, access|windows.SYNCHRONIZE, &attributes, &status, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		options|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	var refusal windows.NTStatus
	if errors.As(err, &refusal) {
		return nil, refusal.Errno()
	}
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), name), nil
}

func openChild(dir *os.File, name string, access, options uint32) (*os.File, error) {
	return openAt(windows.Handle(dir.Fd()), name, access, options)
}

func openDirectory(dir *os.File, name string) (*os.File, error) {
	child, err := openChild(dir, name, windows.FILE_GENERIC_READ, windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT)
	if err != nil {
		return nil, err
	}
	info, err := stat(child)
	if err == nil && !info.IsDir() {
		err = errLink
	}
	if err != nil {
		child.Close()
		return nil, err
	}
	return child, nil
}

// openFile opens a file without following links. Windows stores the content of deduplicated and compressed
// files behind a reparse point, and returns it only to an open that does not ask for the point itself, so
// those files are opened a second time and must turn out to be the same file.
func openFile(dir *os.File, name string) (*os.File, error) {
	file, err := openChild(dir, name, windows.FILE_GENERIC_READ, windows.FILE_OPEN_REPARSE_POINT|windows.FILE_NON_DIRECTORY_FILE)
	if err != nil {
		return nil, err
	}
	first, err := inspect(file)
	if err != nil {
		file.Close()
		return nil, err
	}
	remote := first.attributes&(windows.FILE_ATTRIBUTE_RECALL_ON_OPEN|windows.FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS) != 0
	if !remote && (first.tag == 0 || first.tag&tagCloudFamily == tagCloud || !first.Mode().IsRegular()) {
		return file, nil
	}
	defer file.Close()
	if remote {
		return nil, errCloud
	}
	content, err := openChild(dir, name, windows.FILE_GENERIC_READ, windows.FILE_NON_DIRECTORY_FILE)
	if err != nil {
		return nil, err
	}
	second, err := inspect(content)
	if err == nil && second.id != first.id {
		err = errChanged
	}
	if err != nil {
		content.Close()
		return nil, err
	}
	return content, nil
}

type fileID struct{ volume, high, low uint32 }

type fileInfo struct {
	name       string
	size       int64
	modified   time.Time
	attributes uint32
	tag        uint32
	id         fileID
}

func (f *fileInfo) Name() string       { return f.name }
func (f *fileInfo) Size() int64        { return f.size }
func (f *fileInfo) ModTime() time.Time { return f.modified }
func (f *fileInfo) IsDir() bool        { return f.Mode().IsDir() }
func (f *fileInfo) Sys() any           { return nil }

func (f *fileInfo) Mode() fs.FileMode {
	switch f.tag {
	case tagSymlink, tagMountPoint:
		return fs.ModeSymlink
	case tagAppLink, tagUnixSocket, tagLinuxFifo, tagLinuxChar, tagLinuxBlock, tagLinuxLink:
		return fs.ModeIrregular
	}
	if f.attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return fs.ModeDir
	}
	return 0
}

func inspect(file *os.File) (*fileInfo, error) {
	handle := windows.Handle(file.Fd())
	var raw windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &raw); err != nil {
		return nil, err
	}
	info := &fileInfo{name: file.Name(), size: int64(raw.FileSizeHigh)<<32 | int64(raw.FileSizeLow),
		modified: time.Unix(0, raw.LastWriteTime.Nanoseconds()), attributes: raw.FileAttributes,
		id: fileID{raw.VolumeSerialNumber, raw.FileIndexHigh, raw.FileIndexLow}}
	if raw.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		var point struct{ attributes, tag uint32 }
		if err := windows.GetFileInformationByHandleEx(handle, windows.FileAttributeTagInfo,
			(*byte)(unsafe.Pointer(&point)), uint32(unsafe.Sizeof(point))); err != nil {
			return nil, err
		}
		info.tag = point.tag
	}
	return info, nil
}

func stat(file *os.File) (os.FileInfo, error) {
	info, err := inspect(file)
	if err != nil {
		return nil, err
	}
	return info, nil
}

func lstat(dir *os.File, name string) (os.FileInfo, error) {
	child, err := openChild(dir, name, windows.FILE_READ_ATTRIBUTES, windows.FILE_OPEN_REPARSE_POINT)
	if err != nil {
		return nil, err
	}
	defer child.Close()
	return stat(child)
}

func readlink(dir *os.File, name string) (string, error) {
	link, err := openChild(dir, name, windows.FILE_READ_ATTRIBUTES, windows.FILE_OPEN_REPARSE_POINT)
	if err != nil {
		return "", err
	}
	defer link.Close()
	data := make([]byte, maxReparseData)
	var size uint32
	if err := windows.DeviceIoControl(windows.Handle(link.Fd()), windows.FSCTL_GET_REPARSE_POINT, nil, 0,
		&data[0], uint32(len(data)), &size, nil); err != nil {
		return "", err
	}
	return linkTarget(data[:size])
}

// linkTarget reads a REPARSE_DATA_BUFFER: the name shown to people when there is one, else the real one.
func linkTarget(data []byte) (string, error) {
	if len(data) < 16 {
		return "", errors.New("liên kết hỏng")
	}
	names := data[16:]
	if binary.LittleEndian.Uint32(data) == tagSymlink {
		names = names[min(4, len(names)):]
	}
	for _, field := range []int{12, 8} {
		start, length := int(binary.LittleEndian.Uint16(data[field:])), int(binary.LittleEndian.Uint16(data[field+2:]))
		if length == 0 || start+length > len(names) {
			continue
		}
		units := make([]uint16, length/2)
		for i := range units {
			units[i] = binary.LittleEndian.Uint16(names[start+2*i:])
		}
		return strings.TrimPrefix(string(utf16.Decode(units)), `\??\`), nil
	}
	return "", errors.New("liên kết không có đích")
}

// describe maps the one Windows attribute that the recipe can hold. Access control lists are not backed up.
func describe(info os.FileInfo, name, kind string) metadata {
	mode := uint32(0o644)
	if kind == "dir" {
		mode = 0o755
	} else if info.(*fileInfo).attributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
		mode = 0o444
	}
	return metadata{Path: name[1:], Type: kind, Mode: mode, Mtime: info.ModTime().UnixNano()}
}

func prefetch(*os.File, int64) {}

// wire turns C:\Users\an into /C:/Users/an, the form the protocol uses for a Windows path.
func wire(name string) string {
	return "/" + strings.ToUpper(name[:1]) + strings.TrimRight(strings.ReplaceAll(name[1:], `\`, "/"), "/")
}

func native(name string) string {
	if len(name) < 3 || name[2] != ':' {
		return name
	}
	if len(name) == 3 {
		return name[1:] + `\`
	}
	return strings.ReplaceAll(name[1:], "/", `\`)
}

func checkLocal(name string) error {
	if len(name) < 3 || name[1] != ':' || (name[2] != '\\' && name[2] != '/') {
		return fmt.Errorf(`%s phải có tên ổ đĩa, ví dụ C:\DuLieu`, name)
	}
	drive, err := windows.UTF16PtrFromString(name[:2] + `\`)
	if err != nil {
		return err
	}
	switch windows.GetDriveType(drive) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE:
		return nil
	case windows.DRIVE_NO_ROOT_DIR:
		return fmt.Errorf("Máy này không có ổ %s", name[:2])
	}
	return fmt.Errorf("%s không phải ổ đĩa gắn trong máy. Agent không backup được ổ mạng hoặc ổ CD", name[:2])
}
