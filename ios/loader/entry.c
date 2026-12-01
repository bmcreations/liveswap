// Runs when dyld loads liveswap_loader.dylib into the app, before main(). Swift has no constructor
// attribute, so this shim calls the @_cdecl function in Liveswap.swift.
extern void liveswap_loader_entry(void);

__attribute__((constructor)) static void liveswap_loader_init(void) {
    liveswap_loader_entry();
}
