package sun_path

import "syscall"

const Max = len(syscall.RawSockaddrUnix{}.Path) - 1
