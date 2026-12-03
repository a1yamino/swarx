package ptyhost

import (
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// See <sys/proc_info.h>. proc_vnodepathinfo contains the cwd and root
// vnode_info_path records. On both Darwin architectures vip_path starts
// after the 152-byte vnode_info.
type vnodeInfoPath struct {
	_    [152]byte
	path [unix.PathMax]byte
}

type procPIDInfoFunc func(pid, flavor int32, arg uint64, buffer unsafe.Pointer, size int32) int32

var loadProcPIDInfo = sync.OnceValue(func() procPIDInfoFunc {
	symbol, err := purego.Dlsym(purego.RTLD_DEFAULT, "proc_pidinfo")
	if err != nil {
		return nil
	}
	var read procPIDInfoFunc
	purego.RegisterFunc(&read, symbol)
	return read
})

func processCwd(pid int) string {
	const pidVnodePathInfo = 9 // PROC_PIDVNODEPATHINFO
	read := loadProcPIDInfo()
	if read == nil {
		return ""
	}
	var paths [2]vnodeInfoPath
	size := int32(unsafe.Sizeof(paths))
	if read(int32(pid), pidVnodePathInfo, 0, unsafe.Pointer(&paths), size) != size {
		return ""
	}
	return unix.ByteSliceToString(paths[0].path[:])
}
