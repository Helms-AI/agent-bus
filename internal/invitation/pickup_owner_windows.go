package invitation

import (
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

func makeCredentials(base *os.Root) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sid := user.User.Sid.String()
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;OICI;FA;;;" + sid + ")")
	if err != nil {
		return err
	}
	path, err := windows.UTF16PtrFromString(filepath.Join(base.Name(), "credentials"))
	if err != nil {
		return err
	}
	attrs := windows.SecurityAttributes{SecurityDescriptor: sd}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	return windows.CreateDirectory(path, &attrs)
}

// Windows mode bits carry no ACL information. Check the open handle separately.
func privateCredential(info os.FileInfo, dir bool) bool {
	return (dir && info.IsDir()) || (!dir && info.Mode().IsRegular())
}

func privateHandle(file *os.File, dir bool) bool {
	raw, err := file.SyscallConn()
	if err != nil {
		return false
	}
	valid := false
	err = raw.Control(func(fd uintptr) { valid = ownerOnly(windows.Handle(fd), dir) })
	return err == nil && valid
}

func ownerOnly(h windows.Handle, dir bool) bool {
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (!dir && info.NumberOfLinks != 1) {
		return false
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.Equals(user.User.Sid) {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount != 1 {
		return false
	}
	const fileAllAccess = 0x1f01ff
	var ace *windows.ACCESS_ALLOWED_ACE
	if windows.GetAce(acl, 0, &ace) != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Mask != fileAllAccess {
		return false
	}
	// ACCESS_ALLOWED_ACE ends with a variable-length SID in the native ACL.
	return (*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(user.User.Sid)
}
