// Runs when dyld loads liveswap_loader.dylib into the app, before main(). Swift has no constructor
// attribute, so this shim calls the @_cdecl function in Liveswap.swift.
//
// Two copies can load into one process: a build for a Revyl simulator links the loader, and a
// local simulator launch through loupe inserts another with DYLD_INSERT_LIBRARIES. Each has its
// own Swift state, so only the first to run starts; the environment is what they share. The pid
// is the value, so a child process that inherits the variable still starts its own.
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

extern void liveswap_loader_entry(void);

__attribute__((constructor)) static void liveswap_loader_init(void) {
    char pid[24];
    snprintf(pid, sizeof pid, "%d", (int)getpid());
    const char *running = getenv("LIVESWAP_LOADER_PID");
    if (running && strcmp(running, pid) == 0) {
        return;
    }
    setenv("LIVESWAP_LOADER_PID", pid, 1);
    liveswap_loader_entry();
}
