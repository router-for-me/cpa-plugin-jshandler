//go:build cgo && (linux || darwin || freebsd)

package main

/*
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdint.h>

extern int32_t cliproxy_plugin_init_v2(void*, void*);

static const char* jshandler_shared_object_path() {
	Dl_info info;
	if (dladdr((void*)&cliproxy_plugin_init_v2, &info) == 0 || info.dli_fname == NULL) {
		return NULL;
	}
	return info.dli_fname;
}
*/
import "C"

func sharedLibraryPath() string {
	sharedObjectPath := C.jshandler_shared_object_path()
	if sharedObjectPath == nil {
		return ""
	}
	return C.GoString(sharedObjectPath)
}
