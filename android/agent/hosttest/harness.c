// Runs liveswap_agent.c on the host against fake JavaVM, JNIEnv and jvmtiEnv tables, so
// its control flow can be checked without a device: what each attach returns, what it logs, and
// that it releases what it takes. It says nothing about ART's behaviour.
// Built and run by TestAgentOnHost (agent_host_test.go):
//   cc -I hosttest -I $JAVA_HOME/include -I $JAVA_HOME/include/<os> hosttest/harness.c
#include <jni.h>
#include <jvmti.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include "android/log.h"

// The agent's own heap and file reads go through these, so a test can count them and cut a
// read short.
static int heap_live;
static int short_read;
static void *t_malloc(size_t n) {
    void *p = malloc(n);
    if (p) heap_live++;
    return p;
}
static void t_free(void *p) {
    if (p) heap_live--;
    free(p);
}
static size_t t_fread(void *buf, size_t size, size_t n, FILE *f) {
    size_t got = fread(buf, size, n, f);
    return short_read && got > 0 ? got - 1 : got;
}

#define malloc t_malloc
#define free t_free
#define fread t_fread
#include "../liveswap_agent.c"
#undef malloc
#undef free
#undef fread

static char logbuf[16384];
int __android_log_print(int prio, const char *tag, const char *fmt, ...) {
    (void)tag;
    size_t used = strlen(logbuf);
    if (used >= sizeof logbuf - 1) return 0;
    snprintf(logbuf + used, sizeof logbuf - used, "%c ", prio == ANDROID_LOG_ERROR ? 'E' : 'I');
    used = strlen(logbuf);
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(logbuf + used, sizeof logbuf - used, fmt, ap);
    va_end(ap);
    used = strlen(logbuf);
    if (used < sizeof logbuf - 1) strcat(logbuf, "\n");
    return 1;
}

// What a scenario sets, and what the fakes count.
static struct {
    jint jvmti_getenv;         // GetEnv(JVMTI_VERSION_1_2) result
    jint jni_getenv;           // GetEnv(JNI_VERSION_1_6) result
    int second_env;            // GetEnv(JVMTI_VERSION_1_2) hands out ti2 instead of ti
    jvmtiError add_caps;       // AddCapabilities result
    jvmtiError loaded_classes; // GetLoadedClasses result
    int object_sig_fails;      // GetClassSignature fails for java.lang.Object
    int new_global_fails;      // NewGlobalRef returns NULL
    jvmtiError redefine;       // RedefineClasses result
    // Runtime mode.
    const char *throw_in;      // the step that throws: a class FindClass looks up, a method name
                               // a Call*/NewObject runs, "id:<name>" for its method lookup, or
                               // NewByteArray
    int no_app;                // ActivityThread.currentApplication() returns null
    jboolean start_result;     // what Liveswap.start returns
    jint register_rc;          // RegisterNatives result; non-zero also throws, as ART does
    // The native redefine's arguments (1-based indexes; 0 for none).
    int null_dex_at;           // GetObjectArrayElement(dexes, i) returns null
    int bytes_fail_at;         // GetByteArrayElements fails, with an OutOfMemoryError pending
} cfg;
static int jvmti_allocs, disposed, redefines;
static jint redefined_len;
static int redefined; // index in loaded of the class RedefineClasses got, or -1
static jint redefine_n;
static jvmtiEnv *redefine_env, *disposed_env;

static const char *const loaded[] = { "Ljava/lang/Object;", "Lcom/example/Foo;" };
enum { nloaded = sizeof loaded / sizeof loaded[0] };

// JNI references. As in ART, GetLoadedClasses returns local refs and NewGlobalRef a new global
// ref; each dies when deleted. cls is a class's index in loaded, or -1 for the runtime path's
// objects, which what names ("class:<name>", "app", "str:<text>", ...). A call given a dead ref,
// or a delete of the wrong kind, counts in bad_refs.
enum { LOCAL = 1, GLOBAL };
static struct ref { int kind, live, cls, idx; long len; char what[160]; } refs[256];
static int nrefs, local_refs, global_refs, bad_refs;

static jobject new_obj(int kind, int cls, const char *what, long len) {
    if (nrefs == sizeof refs / sizeof refs[0]) { fprintf(stderr, "harness: out of refs\n"); exit(2); }
    struct ref *r = &refs[nrefs++];
    *r = (struct ref){ kind, 1, cls, 0, len, "" };
    snprintf(r->what, sizeof r->what, "%s", what);
    if (kind == LOCAL) local_refs++; else global_refs++;
    return (jobject)r;
}
static jobject new_ref(int kind, int cls) { return new_obj(kind, cls, "loaded", 0); }
// ref_of returns the live ref o points at, or counts a bad ref and returns NULL.
static struct ref *ref_of(jobject o) {
    uintptr_t p = (uintptr_t)o, lo = (uintptr_t)refs, hi = (uintptr_t)(refs + nrefs);
    struct ref *r = p >= lo && p < hi ? (struct ref *)o : NULL;
    if (!r || !r->live) { bad_refs++; return NULL; }
    return r;
}
static const char *what_of(jobject o) {
    struct ref *r = o ? ref_of(o) : NULL;
    return r ? r->what : "(null)";
}
static void delete_ref(jobject o, int kind) {
    if (!o) return;
    struct ref *r = ref_of(o);
    if (!r) return;
    if (r->kind != kind) { bad_refs++; return; }
    r->live = 0;
    if (kind == LOCAL) local_refs--; else global_refs--;
}

// A pending Java exception, as CheckJNI sees it: a JNI call made while one is pending, other
// than the few the JNI spec allows, counts in while_pending. ART aborts the app on one.
static int pending, while_pending, describes, unexpected;
static char first_while_pending[64];
static void jni_enter(const char *fn) {
    if (pending && !while_pending++) snprintf(first_while_pending, sizeof first_while_pending, "%s", fn);
}
static int throws_here(const char *step) {
    if (cfg.throw_in && strcmp(cfg.throw_in, step) == 0) { pending = 1; return 1; }
    return 0;
}

static jvmtiError JNICALL f_add_caps(jvmtiEnv *e, const jvmtiCapabilities *c) {
    (void)e; (void)c;
    return cfg.add_caps;
}
static jvmtiError JNICALL f_loaded_classes(jvmtiEnv *e, jint *n, jclass **out) {
    (void)e;
    if (cfg.loaded_classes != JVMTI_ERROR_NONE) return cfg.loaded_classes;
    *out = malloc(sizeof(jclass) * nloaded);
    jvmti_allocs++;
    for (int i = 0; i < nloaded; i++) (*out)[i] = (jclass)new_ref(LOCAL, i);
    *n = nloaded;
    return JVMTI_ERROR_NONE;
}
static jvmtiError JNICALL f_class_sig(jvmtiEnv *e, jclass k, char **sig, char **generic) {
    (void)e; (void)generic;
    struct ref *r = ref_of(k);
    if (!r || r->cls < 0 || (cfg.object_sig_fails && r->cls == 0)) return JVMTI_ERROR_INVALID_CLASS;
    *sig = strdup(loaded[r->cls]);
    jvmti_allocs++;
    return JVMTI_ERROR_NONE;
}
static jvmtiError JNICALL f_deallocate(jvmtiEnv *e, unsigned char *p) {
    (void)e;
    if (p) jvmti_allocs--;
    free(p);
    return JVMTI_ERROR_NONE;
}
static jvmtiError JNICALL f_redefine(jvmtiEnv *e, jint n, const jvmtiClassDefinition *defs) {
    redefines++;
    redefine_env = e;
    redefine_n = n;
    redefined_len = 0;
    for (jint i = 0; i < n; i++) {
        struct ref *r = ref_of(defs[i].klass);
        if (i == 0) redefined = r ? r->cls : -1;
        redefined_len += defs[i].class_byte_count;
    }
    return cfg.redefine;
}
static jvmtiError JNICALL f_dispose(jvmtiEnv *e) {
    disposed++;
    disposed_env = e;
    return JVMTI_ERROR_NONE;
}
static struct jvmtiInterface_1_ ti_fns = {
    .AddCapabilities = f_add_caps,
    .GetLoadedClasses = f_loaded_classes,
    .GetClassSignature = f_class_sig,
    .Deallocate = f_deallocate,
    .RedefineClasses = f_redefine,
    .DisposeEnvironment = f_dispose,
};
// Two environments, so a test can tell which one a redefine or a dispose used.
static jvmtiEnv ti = &ti_fns, ti2 = &ti_fns;

// The methods the runtime path may look up. Any other lookup throws NoSuchMethodError and
// counts in unexpected.
static const struct fmethod { const char *cls, *name, *sig; int is_static; } fmethods[] = {
    { "android/app/ActivityThread", "currentApplication", "()Landroid/app/Application;", 1 },
    { "android/content/Context", "getClassLoader", "()Ljava/lang/ClassLoader;", 0 },
    { "java/nio/ByteBuffer", "wrap", "([B)Ljava/nio/ByteBuffer;", 1 },
    { "dalvik/system/InMemoryDexClassLoader", "<init>", "(Ljava/nio/ByteBuffer;Ljava/lang/ClassLoader;)V", 0 },
    { "java/lang/ClassLoader", "loadClass", "(Ljava/lang/String;)Ljava/lang/Class;", 0 },
    { "dev/bmcreations/liveswap/Liveswap", "start", "(Landroid/content/Context;Ljava/lang/String;Ljava/lang/String;)Z", 1 },
};
// What the runtime path did, for the checks.
static struct {
    int finds;                 // FindClass calls
    long wrapped_len;          // length of the array ByteBuffer.wrap got
    char loader_parent[32];    // what InMemoryDexClassLoader's parent argument was
    char loaded_name[96];      // the name loadClass got
    int registered;            // RegisterNatives calls
    JNINativeMethod native;    // the method it registered
    char native_on[96];        // the class it registered it on
    int starts;                // Liveswap.start calls
    char start_context[32], start_server[96], start_target[96];
    int elems_live, bad_release; // GetByteArrayElements buffers not released; releases not JNI_ABORT
} rt;

static jmethodID find_method(jclass k, const char *name, const char *sig, int is_static) {
    char step[64];
    snprintf(step, sizeof step, "id:%s", name);
    if (throws_here(step)) return NULL;
    const char *cls = what_of(k);
    for (size_t i = 0; i < sizeof fmethods / sizeof fmethods[0]; i++) {
        const struct fmethod *m = &fmethods[i];
        if (strncmp(cls, "class:", 6) == 0 && strcmp(cls + 6, m->cls) == 0 && strcmp(name, m->name) == 0 &&
                strcmp(sig, m->sig) == 0 && m->is_static == is_static)
            return (jmethodID)m;
    }
    printf("harness: unexpected method lookup %s.%s%s\n", cls, name, sig);
    unexpected++;
    pending = 1;
    return NULL;
}

static jobject JNICALL f_new_global(JNIEnv *e, jobject o) {
    (void)e;
    jni_enter("NewGlobalRef");
    struct ref *r = ref_of(o);
    return r && !cfg.new_global_fails ? new_obj(GLOBAL, r->cls, r->what, r->len) : NULL;
}
static void JNICALL f_delete_global(JNIEnv *e, jobject o) { (void)e; delete_ref(o, GLOBAL); }
static void JNICALL f_delete_local(JNIEnv *e, jobject o) { (void)e; delete_ref(o, LOCAL); }
static jboolean JNICALL f_exception_check(JNIEnv *e) { (void)e; return pending ? JNI_TRUE : JNI_FALSE; }
static void JNICALL f_exception_describe(JNIEnv *e) { (void)e; describes++; }
static void JNICALL f_exception_clear(JNIEnv *e) { (void)e; pending = 0; }
static jclass JNICALL f_find_class(JNIEnv *e, const char *name) {
    (void)e;
    jni_enter("FindClass");
    rt.finds++;
    if (throws_here(name)) return NULL;
    char what[128];
    snprintf(what, sizeof what, "class:%s", name);
    return (jclass)new_obj(LOCAL, -1, what, 0);
}
static jmethodID JNICALL f_get_method(JNIEnv *e, jclass k, const char *name, const char *sig) {
    (void)e;
    jni_enter("GetMethodID");
    return find_method(k, name, sig, 0);
}
static jmethodID JNICALL f_get_static_method(JNIEnv *e, jclass k, const char *name, const char *sig) {
    (void)e;
    jni_enter("GetStaticMethodID");
    return find_method(k, name, sig, 1);
}
static jobject JNICALL f_call_static_object(JNIEnv *e, jclass k, jmethodID m, ...) {
    (void)e; (void)k;
    jni_enter("CallStaticObjectMethod");
    const struct fmethod *fm = (const struct fmethod *)m;
    if (!fm) { unexpected++; return NULL; }
    if (throws_here(fm->name)) return NULL;
    va_list ap;
    va_start(ap, m);
    jobject out = NULL;
    if (strcmp(fm->name, "currentApplication") == 0) {
        out = cfg.no_app ? NULL : new_obj(LOCAL, -1, "app", 0);
    } else if (strcmp(fm->name, "wrap") == 0) {
        struct ref *r = ref_of(va_arg(ap, jobject));
        rt.wrapped_len = r ? r->len : -1;
        out = new_obj(LOCAL, -1, "buffer", 0);
    } else {
        unexpected++;
    }
    va_end(ap);
    return out;
}
static jobject JNICALL f_call_object(JNIEnv *e, jobject o, jmethodID m, ...) {
    (void)e;
    jni_enter("CallObjectMethod");
    const struct fmethod *fm = (const struct fmethod *)m;
    if (!fm) { unexpected++; return NULL; }
    if (throws_here(fm->name)) return NULL;
    va_list ap;
    va_start(ap, m);
    jobject out = NULL;
    if (strcmp(fm->name, "getClassLoader") == 0 && strcmp(what_of(o), "app") == 0) {
        out = new_obj(LOCAL, -1, "apploader", 0);
    } else if (strcmp(fm->name, "loadClass") == 0 && strcmp(what_of(o), "dexloader") == 0) {
        const char *name = what_of(va_arg(ap, jobject));
        snprintf(rt.loaded_name, sizeof rt.loaded_name, "%s", strncmp(name, "str:", 4) == 0 ? name + 4 : name);
        out = new_obj(LOCAL, -1, "class:dev/bmcreations/liveswap/Liveswap", 0);
    } else {
        printf("harness: %s called on %s\n", fm->name, what_of(o));
        unexpected++;
    }
    va_end(ap);
    return out;
}
static jobject JNICALL f_new_object(JNIEnv *e, jclass k, jmethodID m, ...) {
    (void)e; (void)k;
    jni_enter("NewObject");
    const struct fmethod *fm = (const struct fmethod *)m;
    if (!fm || strcmp(fm->name, "<init>") != 0) { unexpected++; return NULL; }
    if (throws_here(fm->name)) return NULL;
    va_list ap;
    va_start(ap, m);
    jobject buffer = va_arg(ap, jobject), parent = va_arg(ap, jobject);
    va_end(ap);
    if (strcmp(what_of(buffer), "buffer") != 0) unexpected++;
    snprintf(rt.loader_parent, sizeof rt.loader_parent, "%s", what_of(parent));
    return new_obj(LOCAL, -1, "dexloader", 0);
}
static jboolean JNICALL f_call_static_boolean(JNIEnv *e, jclass k, jmethodID m, ...) {
    (void)e; (void)k;
    jni_enter("CallStaticBooleanMethod");
    const struct fmethod *fm = (const struct fmethod *)m;
    if (!fm || strcmp(fm->name, "start") != 0) { unexpected++; return JNI_FALSE; }
    if (throws_here(fm->name)) return JNI_FALSE;
    va_list ap;
    va_start(ap, m);
    jobject context = va_arg(ap, jobject), server = va_arg(ap, jobject), target = va_arg(ap, jobject);
    va_end(ap);
    rt.starts++;
    snprintf(rt.start_context, sizeof rt.start_context, "%s", what_of(context));
    const char *s = what_of(server);
    snprintf(rt.start_server, sizeof rt.start_server, "%s", strncmp(s, "str:", 4) == 0 ? s + 4 : s);
    const char *t = what_of(target);
    snprintf(rt.start_target, sizeof rt.start_target, "%s", strncmp(t, "str:", 4) == 0 ? t + 4 : t);
    return cfg.start_result;
}
static jstring JNICALL f_new_string(JNIEnv *e, const char *s) {
    (void)e;
    jni_enter("NewStringUTF");
    char what[160];
    snprintf(what, sizeof what, "str:%s", s);
    return (jstring)new_obj(LOCAL, -1, what, 0);
}
static jbyteArray JNICALL f_new_byte_array(JNIEnv *e, jsize len) {
    (void)e;
    jni_enter("NewByteArray");
    if (throws_here("NewByteArray")) return NULL;
    return (jbyteArray)new_obj(LOCAL, -1, "bytes", len);
}
static void JNICALL f_set_byte_region(JNIEnv *e, jbyteArray a, jsize start, jsize len, const jbyte *buf) {
    (void)e; (void)buf;
    jni_enter("SetByteArrayRegion");
    struct ref *r = ref_of(a);
    if (r && (start != 0 || len != r->len)) unexpected++;
}
static jint JNICALL f_register_natives(JNIEnv *e, jclass k, const JNINativeMethod *m, jint n) {
    (void)e;
    jni_enter("RegisterNatives");
    rt.registered++;
    snprintf(rt.native_on, sizeof rt.native_on, "%s", what_of(k));
    if (n == 1) rt.native = m[0];
    else unexpected++;
    if (cfg.register_rc != 0) pending = 1;
    return cfg.register_rc;
}
// The native redefine's arrays: a "classes" or "dexes" array holds len elements; a "dex" holds
// len bytes.
static jsize JNICALL f_array_length(JNIEnv *e, jarray a) {
    (void)e;
    jni_enter("GetArrayLength");
    struct ref *r = ref_of(a);
    return r ? (jsize)r->len : 0;
}
static jobject JNICALL f_array_element(JNIEnv *e, jobjectArray a, jsize i) {
    (void)e;
    jni_enter("GetObjectArrayElement");
    struct ref *r = ref_of(a);
    if (!r || i < 0 || i >= r->len) { unexpected++; return NULL; }
    if (strcmp(r->what, "classes") == 0) return new_ref(LOCAL, 1);
    if (cfg.null_dex_at == i + 1) return NULL;
    struct ref *d = (struct ref *)new_obj(LOCAL, -1, "dex", 100 + i);
    d->idx = i;
    return (jobject)d;
}
static jbyte *JNICALL f_byte_elements(JNIEnv *e, jbyteArray a, jboolean *is_copy) {
    (void)e;
    jni_enter("GetByteArrayElements");
    struct ref *r = ref_of(a);
    if (!r) return NULL;
    if (cfg.bytes_fail_at == r->idx + 1) { pending = 1; return NULL; }
    if (is_copy) *is_copy = JNI_TRUE;
    rt.elems_live++;
    return calloc(1, (size_t)r->len);
}
static void JNICALL f_release_bytes(JNIEnv *e, jbyteArray a, jbyte *elems, jint mode) {
    (void)e; (void)a;
    if (mode != JNI_ABORT) rt.bad_release++;
    if (elems) rt.elems_live--;
    free(elems);
}
static struct JNINativeInterface_ jni_fns = {
    .NewGlobalRef = f_new_global,
    .DeleteGlobalRef = f_delete_global,
    .DeleteLocalRef = f_delete_local,
    .ExceptionCheck = f_exception_check,
    .ExceptionDescribe = f_exception_describe,
    .ExceptionClear = f_exception_clear,
    .FindClass = f_find_class,
    .GetMethodID = f_get_method,
    .GetStaticMethodID = f_get_static_method,
    .CallStaticObjectMethod = f_call_static_object,
    .CallObjectMethod = f_call_object,
    .NewObject = f_new_object,
    .CallStaticBooleanMethod = f_call_static_boolean,
    .NewStringUTF = f_new_string,
    .NewByteArray = f_new_byte_array,
    .SetByteArrayRegion = f_set_byte_region,
    .RegisterNatives = f_register_natives,
    .GetArrayLength = f_array_length,
    .GetObjectArrayElement = f_array_element,
    .GetByteArrayElements = f_byte_elements,
    .ReleaseByteArrayElements = f_release_bytes,
};
static JNIEnv jni = &jni_fns;

static jint JNICALL f_getenv(JavaVM *vm, void **penv, jint version) {
    (void)vm;
    if (version == JVMTI_VERSION_1_2) {
        if (cfg.jvmti_getenv != JNI_OK) return cfg.jvmti_getenv;
        *penv = cfg.second_env ? &ti2 : &ti;
        return JNI_OK;
    }
    if (version == JNI_VERSION_1_6) {
        if (cfg.jni_getenv != JNI_OK) return cfg.jni_getenv;
        *penv = &jni;
        return JNI_OK;
    }
    return JNI_EVERSION;
}
static struct JNIInvokeInterface_ vm_fns = { .GetEnv = f_getenv };
static JavaVM vm = &vm_fns;

static char dex[64];
static const long dex_len = 4096;

static int failures;
static const char *scenario;
static jint rc;
static int want_kept; // the scenario expects the agent to keep its jvmtiEnv for the runtime
#define CHECK(cond, ...) do { \
        if (!(cond)) { \
            failures++; \
            printf("FAIL %s: ", scenario); printf(__VA_ARGS__); printf("\n"); \
            printf("  agent log:\n%s", logbuf); \
        } \
    } while (0)

// begin clears what the fakes count before one call into the agent.
static void begin(const char *name) {
    scenario = name;
    logbuf[0] = 0;
    nrefs = local_refs = global_refs = bad_refs = 0;
    jvmti_allocs = disposed = redefines = 0;
    redefined_len = redefine_n = 0;
    redefined = -1;
    redefine_env = disposed_env = NULL;
    heap_live = 0;
    pending = while_pending = describes = unexpected = 0;
    first_while_pending[0] = 0;
    memset(&rt, 0, sizeof rt);
}

// released checks what every call into the agent must do: release every local and global ref,
// heap block and jvmti allocation it took; never use a ref after deleting it; make no JNI call
// with an exception pending; return with none pending.
static void released(void) {
    CHECK(local_refs == 0, "%d local refs left", local_refs);
    CHECK(global_refs == 0, "%d global refs left", global_refs);
    CHECK(bad_refs == 0, "%d calls got a deleted ref or deleted a ref of the other kind", bad_refs);
    CHECK(heap_live == 0, "%d heap blocks left", heap_live);
    CHECK(jvmti_allocs == 0, "%d jvmti allocations left", jvmti_allocs);
    CHECK(while_pending == 0, "%d JNI calls ran with an exception pending, the first %s", while_pending, first_while_pending);
    CHECK(!pending, "returned with an exception pending");
    CHECK(unexpected == 0, "%d calls the harness did not expect", unexpected);
}

// attach runs one Agent_OnAttach with the options (NULL for none), then checks what every
// attach must do: return JNI_OK, so ART raises no IOException and ActivityThread doesn't attach
// a second time with a null class loader; dispose the jvmtiEnv it got unless the runtime kept
// it; and what released checks.
static void attach(const char *name, const char *options) {
    begin(name);
    char *opts = NULL;
    if (options) {
        opts = malloc(strlen(options) + strlen(dex) + 1);
        // %s in the options stands for the dex file's path.
        const char *at = strstr(options, "%s");
        if (at) sprintf(opts, "%.*s%s%s", (int)(at - options), options, dex, at + 2);
        else strcpy(opts, options);
    }
    rc = Agent_OnAttach(&vm, opts, NULL);
    free(opts);
    CHECK(rc == JNI_OK, "Agent_OnAttach returned %d, want JNI_OK", rc);
    int want = cfg.jvmti_getenv == JNI_OK && !want_kept ? 1 : 0;
    CHECK(disposed == want, "DisposeEnvironment ran %d times, want %d", disposed, want);
    released();
}

// redefine_natively calls the native Liveswap.redefine with nclasses classes and ndexes dexes
// (dex i holds 100+i bytes), then checks that it released what it took.
static jint redefine_natively(const char *name, jsize nclasses, jsize ndexes) {
    begin(name);
    jobject classes = new_obj(LOCAL, -1, "classes", nclasses), dexes = new_obj(LOCAL, -1, "dexes", ndexes);
    jint got = liveswap_redefine(&jni, NULL, classes, dexes);
    jni_fns.DeleteLocalRef(&jni, classes);
    jni_fns.DeleteLocalRef(&jni, dexes);
    released();
    CHECK(rt.elems_live == 0, "%d byte array buffers not released", rt.elems_live);
    CHECK(rt.bad_release == 0, "%d releases did not pass JNI_ABORT", rt.bad_release);
    return got;
}

static void logged(const char *want) {
    CHECK(strstr(logbuf, want) != NULL, "log lacks \"%s\"", want);
}

static void not_logged(const char *unwanted) {
    CHECK(strstr(logbuf, unwanted) == NULL, "log has \"%s\"", unwanted);
}

static void reset(void) {
    memset(&cfg, 0, sizeof cfg);
    short_read = 0;
    want_kept = 0;
    runtime_jvmti = NULL; // a new process
}

static const char *const server = "http://10.0.2.2:18493";
static const char *const target = "emulator-5554";

int main(void) {
    snprintf(dex, sizeof dex, "/tmp/liveswap-agent-hosttest-XXXXXX");
    int fd = mkstemp(dex);
    if (fd < 0) { perror("mkstemp"); return 2; }
    static unsigned char bytes[4096];
    if (write(fd, bytes, sizeof bytes) != (ssize_t)sizeof bytes) { perror("write"); return 2; }
    close(fd);
    char empty[64];
    snprintf(empty, sizeof empty, "/tmp/liveswap-agent-hosttest-XXXXXX");
    fd = mkstemp(empty);
    if (fd < 0) { perror("mkstemp"); return 2; }
    close(fd);

    reset();
    attach("redefine succeeds", "class=Lcom/example/Foo;,dex=%s");
    CHECK(redefines == 1, "RedefineClasses ran %d times", redefines);
    CHECK(redefined == 1, "redefined class %d, want 1 (Foo)", redefined);
    CHECK(redefined_len == dex_len, "redefined with %d bytes, want %ld", redefined_len, dex_len);
    logged("jvmtiError=0");

    reset();
    cfg.redefine = JVMTI_ERROR_INVALID_CLASS_FORMAT;
    attach("redefine fails", "class=Lcom/example/Foo;,dex=%s");
    CHECK(redefines == 1, "RedefineClasses ran %d times", redefines);
    logged("E RedefineClasses(1) Lcom/example/Foo;");
    logged("jvmtiError=60");

    reset();
    attach("class not loaded", "class=Lcom/example/Nope;,dex=%s");
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E class Lcom/example/Nope; not loaded");

    reset();
    cfg.loaded_classes = JVMTI_ERROR_WRONG_PHASE;
    attach("GetLoadedClasses fails", "class=Lcom/example/Foo;,dex=%s");
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E GetLoadedClasses failed: jvmtiError=112");
    not_logged("not loaded");

    reset();
    cfg.new_global_fails = 1;
    attach("NewGlobalRef fails", "class=Lcom/example/Foo;,dex=%s");
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E NewGlobalRef(Lcom/example/Foo;) returned NULL");
    not_logged("not loaded");

    reset();
    cfg.object_sig_fails = 1;
    attach("GetClassSignature fails for another class", "class=Lcom/example/Foo;,dex=%s");
    CHECK(redefines == 1, "RedefineClasses ran %d times", redefines);
    CHECK(redefined == 1, "redefined class %d, want 1 (Foo)", redefined);

    reset();
    char empty_opts[128];
    snprintf(empty_opts, sizeof empty_opts, "class=Lcom/example/Foo;,dex=%s", empty);
    attach("empty dex", empty_opts);
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E read ");

    reset();
    attach("dex missing on disk", "class=Lcom/example/Foo;,dex=/nonexistent/liveswap_patch.dex");
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E open /nonexistent/liveswap_patch.dex failed");

    reset();
    short_read = 1;
    attach("short read", "class=Lcom/example/Foo;,dex=%s");
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E read ");

    reset();
    attach("no options", NULL);
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("no class= or dex= option");

    reset();
    attach("class only", "class=Lcom/example/Foo;");
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E missing dex=");

    reset();
    attach("dex only", "dex=%s");
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E missing class=");

    reset();
    attach("empty class", "class=,dex=%s");
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E missing class=");

    reset();
    attach("typo'd dex key", "class=Lcom/example/Foo;,dexpath=%s");
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E unknown option \"dexpath\"");
    logged("E missing dex=");

    reset();
    char long_opts[700];
    // class= at 600 characters, past the agent's 511.
    snprintf(long_opts, sizeof long_opts, "class=L%0598d;,dex=%%s", 0);
    attach("class value too long", long_opts);
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E class= is 600 characters; the agent takes at most 511");

    reset();
    char long_dex[700];
    snprintf(long_dex, sizeof long_dex, "class=Lcom/example/Foo;,dex=/%0599d", 0);
    attach("dex value too long", long_dex);
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E dex= is 600 characters; the agent takes at most 511");
    not_logged("open ");

    reset();
    attach("unknown key beside both", "class=Lcom/example/Foo;,verbose,dex=%s");
    CHECK(redefines == 1, "RedefineClasses ran %d times", redefines);
    logged("E unknown option \"verbose\"");

    reset();
    cfg.add_caps = JVMTI_ERROR_NOT_AVAILABLE;
    attach("AddCapabilities fails", "class=Lcom/example/Foo;,dex=%s");
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E AddCapabilities(can_redefine_classes)=98");

    reset();
    cfg.jni_getenv = JNI_EDETACHED;
    attach("GetEnv(jni) fails", "class=Lcom/example/Foo;,dex=%s");
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("E GetEnv(jni)");

    reset();
    cfg.jvmti_getenv = JNI_EVERSION;
    attach("GetEnv(jvmti) fails", "class=Lcom/example/Foo;,dex=%s");
    logged("E GetEnv(jvmti)=-3");

    // Runtime mode: load the runtime dex into the app and start it.
    char runtime_opts[160];
    snprintf(runtime_opts, sizeof runtime_opts, "runtime=%%s,server=%s,target=%s", server, target);

    reset();
    cfg.start_result = JNI_TRUE;
    want_kept = 1;
    attach("runtime starts", runtime_opts);
    CHECK(rt.wrapped_len == dex_len, "ByteBuffer.wrap got %ld bytes, want %ld", rt.wrapped_len, dex_len);
    CHECK(strcmp(rt.loader_parent, "apploader") == 0, "InMemoryDexClassLoader parent %s, want the app's class loader", rt.loader_parent);
    CHECK(strcmp(rt.loaded_name, "dev.bmcreations.liveswap.Liveswap") == 0, "loadClass(%s)", rt.loaded_name);
    CHECK(rt.registered == 1, "RegisterNatives ran %d times", rt.registered);
    CHECK(strcmp(rt.native_on, "class:dev/bmcreations/liveswap/Liveswap") == 0, "registered on %s", rt.native_on);
    CHECK(rt.native.name && strcmp(rt.native.name, "redefine") == 0, "registered %s", rt.native.name);
    CHECK(rt.native.signature && strcmp(rt.native.signature, "([Ljava/lang/Class;[[B)I") == 0, "registered signature %s", rt.native.signature);
    CHECK(rt.native.fnPtr == (void *)liveswap_redefine, "registered another function");
    CHECK(rt.starts == 1, "Liveswap.start ran %d times", rt.starts);
    CHECK(strcmp(rt.start_context, "app") == 0, "Liveswap.start got context %s", rt.start_context);
    CHECK(strcmp(rt.start_server, server) == 0, "Liveswap.start got server %s", rt.start_server);
    CHECK(strcmp(rt.start_target, target) == 0, "Liveswap.start got target %s", rt.start_target);
    CHECK(runtime_jvmti == &ti, "the runtime's jvmtiEnv is not the attach's");
    CHECK(redefines == 0, "RedefineClasses ran");
    logged("runtime started");

    // The runtime calls Liveswap.redefine on its poll thread, with the env the attach kept.
    jint got = redefine_natively("native redefine", 2, 2);
    CHECK(got == 0, "redefine returned %d, want 0", got);
    CHECK(redefines == 1, "RedefineClasses ran %d times", redefines);
    CHECK(redefine_n == 2, "RedefineClasses got %d classes, want 2", redefine_n);
    CHECK(redefined_len == 201, "RedefineClasses got %d bytes, want 201", redefined_len);
    CHECK(redefine_env == &ti, "RedefineClasses used another jvmtiEnv");

    cfg.redefine = JVMTI_ERROR_FAILS_VERIFICATION;
    got = redefine_natively("native redefine passes the jvmtiError back", 1, 1);
    CHECK(got == JVMTI_ERROR_FAILS_VERIFICATION, "redefine returned %d, want 62", got);
    logged("E RedefineClasses(1) jvmtiError=62");
    cfg.redefine = JVMTI_ERROR_NONE;

    got = redefine_natively("native redefine: counts differ", 2, 1);
    CHECK(got == 1998, "redefine returned %d, want 1998", got);
    CHECK(redefines == 0, "RedefineClasses ran");

    got = redefine_natively("native redefine: more than 64 classes", 65, 65);
    CHECK(got == 1998, "redefine returned %d, want 1998", got);
    CHECK(redefines == 0, "RedefineClasses ran");

    cfg.null_dex_at = 2;
    got = redefine_natively("native redefine: a null dex", 3, 3);
    CHECK(got == 1998, "redefine returned %d, want 1998", got);
    CHECK(redefines == 0, "RedefineClasses ran");
    cfg.null_dex_at = 0;

    cfg.bytes_fail_at = 2;
    got = redefine_natively("native redefine: GetByteArrayElements fails", 3, 3);
    CHECK(got == 1997, "redefine returned %d, want 1997", got);
    CHECK(redefines == 0, "RedefineClasses ran");
    cfg.bytes_fail_at = 0;

    got = redefine_natively("native redefine: no classes", 0, 0);
    CHECK(got == 0, "redefine returned %d, want 0", got);
    CHECK(redefines == 0, "RedefineClasses ran");

    // A second attach of the same .so in the same process: the runtime keeps the first env.
    jvmtiEnv *first = runtime_jvmti;
    reset();
    runtime_jvmti = first;
    cfg.second_env = 1;
    cfg.start_result = JNI_TRUE;
    attach("second attach in the same process", runtime_opts);
    CHECK(rt.starts == 0, "Liveswap.start ran %d times", rt.starts);
    CHECK(rt.finds == 0, "FindClass ran %d times", rt.finds);
    CHECK(disposed_env == &ti2, "disposed the runtime's jvmtiEnv instead of the new one");
    CHECK(runtime_jvmti == &ti, "the runtime's jvmtiEnv changed");
    logged("already running");
    got = redefine_natively("native redefine after a second attach", 1, 1);
    CHECK(got == 0, "redefine returned %d, want 0", got);
    CHECK(redefine_env == &ti, "RedefineClasses used another jvmtiEnv");

    reset();
    got = redefine_natively("native redefine with no runtime started", 1, 1);
    CHECK(got == 1999, "redefine returned %d, want 1999", got);
    CHECK(redefines == 0, "RedefineClasses ran");

    // Another copy of the agent (a re-copied .so) already started a runtime: Liveswap.start
    // returns false, and this copy keeps nothing.
    reset();
    cfg.start_result = JNI_FALSE;
    attach("Liveswap.start returns false", runtime_opts);
    CHECK(rt.starts == 1, "Liveswap.start ran %d times", rt.starts);
    CHECK(runtime_jvmti == NULL, "kept a jvmtiEnv");
    logged("Liveswap.start returned false");

    // attach.sh and older loupe launches pass no target: start gets "", and the server treats
    // the app as it did before the option.
    reset();
    cfg.start_result = JNI_TRUE;
    want_kept = 1;
    attach("runtime starts without target=", "runtime=%s,server=http://10.0.2.2:18493");
    CHECK(rt.starts == 1, "Liveswap.start ran %d times", rt.starts);
    CHECK(strcmp(rt.start_target, "") == 0, "Liveswap.start got target %s, want empty", rt.start_target);

    reset();
    cfg.no_app = 1;
    cfg.start_result = JNI_TRUE;
    attach("no Application yet", runtime_opts);
    CHECK(rt.starts == 0, "Liveswap.start ran %d times", rt.starts);
    CHECK(runtime_jvmti == NULL, "kept a jvmtiEnv");
    logged("E ActivityThread.currentApplication() is null");

    // Each step that can throw: the agent logs it, clears it, and starts nothing.
    static const char *const throwing[] = {
        "android/app/ActivityThread", "id:currentApplication", "currentApplication",
        "android/content/Context", "getClassLoader", "NewByteArray", "java/nio/ByteBuffer", "wrap",
        "dalvik/system/InMemoryDexClassLoader", "id:<init>", "<init>", "java/lang/ClassLoader",
        "loadClass", "id:start", "start",
    };
    for (size_t i = 0; i < sizeof throwing / sizeof throwing[0]; i++) {
        char name[96];
        snprintf(name, sizeof name, "%s throws", throwing[i]);
        reset();
        cfg.start_result = JNI_TRUE;
        cfg.throw_in = throwing[i];
        attach(name, runtime_opts);
        CHECK(rt.starts == 0, "Liveswap.start ran %d times", rt.starts);
        CHECK(runtime_jvmti == NULL, "kept a jvmtiEnv");
        CHECK(describes == 1, "ExceptionDescribe ran %d times, want 1", describes);
        logged(" threw");
    }

    reset();
    cfg.start_result = JNI_TRUE;
    cfg.register_rc = JNI_ERR;
    attach("RegisterNatives fails", runtime_opts);
    CHECK(rt.starts == 0, "Liveswap.start ran %d times", rt.starts);
    CHECK(runtime_jvmti == NULL, "kept a jvmtiEnv");
    logged("E RegisterNatives(dev.bmcreations.liveswap.Liveswap.redefine)");

    reset();
    cfg.start_result = JNI_TRUE;
    attach("runtime without server", "runtime=%s");
    CHECK(rt.finds == 0, "FindClass ran %d times", rt.finds);
    logged("E missing server=");

    reset();
    attach("server without runtime", "server=http://10.0.2.2:18493");
    CHECK(rt.finds == 0, "FindClass ran %d times", rt.finds);
    logged("E missing runtime=");

    reset();
    attach("runtime and class together", "runtime=%s,server=http://10.0.2.2:18493,class=Lcom/example/Foo;");
    CHECK(rt.finds == 0 && redefines == 0, "FindClass ran %d times, RedefineClasses %d", rt.finds, redefines);
    logged("E runtime=/server= and class=/dex= are separate modes");

    reset();
    cfg.start_result = JNI_TRUE;
    attach("runtime dex missing on disk", "runtime=/nonexistent/liveswap-runtime.dex,server=http://10.0.2.2:18493");
    CHECK(rt.finds == 0, "FindClass ran %d times", rt.finds);
    logged("E open /nonexistent/liveswap-runtime.dex failed");

    reset();
    cfg.start_result = JNI_TRUE;
    cfg.add_caps = JVMTI_ERROR_NOT_AVAILABLE;
    attach("runtime: AddCapabilities fails", runtime_opts);
    CHECK(rt.finds == 0, "FindClass ran %d times", rt.finds);
    logged("E AddCapabilities(can_redefine_classes)=98");

    reset();
    cfg.start_result = JNI_TRUE;
    cfg.jni_getenv = JNI_EDETACHED;
    attach("runtime: GetEnv(jni) fails", runtime_opts);
    CHECK(rt.finds == 0, "FindClass ran %d times", rt.finds);
    logged("E GetEnv(jni)");

    reset();
    char long_server[700];
    snprintf(long_server, sizeof long_server, "runtime=%%s,server=http://%0593d", 0);
    attach("server value too long", long_server);
    CHECK(rt.finds == 0, "FindClass ran %d times", rt.finds);
    logged("E server= is 600 characters; the agent takes at most 511");

    unlink(dex);
    unlink(empty);
    if (failures) { printf("%d failed checks\n", failures); return 1; }
    printf("ok: every attach returned JNI_OK and released what it took\n");
    return 0;
}
