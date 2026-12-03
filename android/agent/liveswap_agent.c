// Generic JVMTI agent for liveswap. Attached from outside the app:
//
//   adb shell cmd activity attach-agent <pkg> <code_cache>/libliveswap.so=<options>
//
// ART calls Agent_OnAttach inside the app process, on its main thread. The agent has no
// app-named JNI symbols, and runs in one of two modes, picked by its options (comma separated):
//
//   runtime=<path>,server=<url>[,target=<id>]
//       Load the liveswap runtime dex at <path> (readable by the app) into the app, in a class
//       loader whose parent is the app's own, register the native Liveswap.redefine on it, and
//       call Liveswap.start(application, <url>, <id>). The runtime polls <url> on its own thread
//       and redefines each patch through this agent's jvmtiEnv, which the agent keeps for it. <id>
//       is the loupe target the app was launched on; the runtime sends it to the server, which
//       turns away an app attached on another device than the last launch's.
//   class=<JNI signature>,dex=<path>
//       Redefine the one loaded class <signature> (e.g. Lcom/example/Foo;) from the dex at
//       <path>, log the jvmtiError and keep nothing. The proof from step 1.
//
// Agent_OnAttach returns JNI_OK even when the attach fails, and logs the failure instead. ART
// turns a non-zero result into an IOException, and ActivityThread.handleAttachAgent then tries
// the attach again with a null class loader. `cmd activity attach-agent` exits 0 either way (it
// hands off over a oneway binder call), so the liveswap log tag is where a failure shows.
//
// hosttest/harness.c runs this file on the host against fake JNI and JVMTI tables.
#include <jni.h>
#include <jvmti.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <android/log.h>

#define TAG "liveswap"
#define LOGI(...) __android_log_print(ANDROID_LOG_INFO, TAG, __VA_ARGS__)
#define LOGE(...) __android_log_print(ANDROID_LOG_ERROR, TAG, __VA_ARGS__)
// LOGR logs at error level when the JVMTI call it reports failed.
#define LOGR(err, ...) __android_log_print((err) == JVMTI_ERROR_NONE ? ANDROID_LOG_INFO : ANDROID_LOG_ERROR, TAG, __VA_ARGS__)

// An option the agent takes: its key and the buffer its value is copied into.
struct option { const char *key; char *val; size_t cap; };

// parse_options copies each known option's value into its buffer, leaving "" for one that is
// absent or empty, and logs every other option. It returns -1, after logging which one, when a
// value doesn't fit its buffer, and 0 otherwise.
static int parse_options(const char *options, struct option *opts, size_t nopts) {
    int rc = 0;
    for (size_t i = 0; i < nopts; i++) opts[i].val[0] = 0;
    for (const char *p = options; p && *p;) {
        const char *end = strchr(p, ',');
        size_t len = end ? (size_t)(end - p) : strlen(p);
        const char *eq = memchr(p, '=', len);
        size_t klen = eq ? (size_t)(eq - p) : len;
        struct option *o = NULL;
        for (size_t i = 0; eq && i < nopts && !o; i++) {
            if (strlen(opts[i].key) == klen && strncmp(p, opts[i].key, klen) == 0) o = &opts[i];
        }
        if (o) {
            size_t vlen = len - klen - 1;
            if (vlen >= o->cap) {
                LOGE("%s= is %zu characters; the agent takes at most %zu", o->key, vlen, o->cap - 1);
                rc = -1;
            } else {
                memcpy(o->val, eq + 1, vlen);
                o->val[vlen] = 0;
            }
        } else if (len > 0) {
            LOGE("unknown option \"%.*s\"; the options are runtime=<dex path>,server=<url>[,target=<id>] or "
                 "class=<JNI signature>,dex=<path>", (int)klen, p);
        }
        p = end ? end + 1 : NULL;
    }
    return rc;
}

// FindClass from Agent_OnAttach sees the boot class loader's view, not the app's, so walk
// every loaded class and compare signatures. It logs why it returns NULL. The caller deletes the
// global ref it returns.
static jclass find_loaded(jvmtiEnv *jvmti, JNIEnv *env, const char *sig) {
    jint n = 0;
    jclass *classes = NULL;
    jvmtiError e = (*jvmti)->GetLoadedClasses(jvmti, &n, &classes);
    if (e != JVMTI_ERROR_NONE) { LOGE("GetLoadedClasses failed: jvmtiError=%d", e); return NULL; }
    jclass found = NULL;
    int matched = 0;
    for (jint i = 0; i < n && !matched; i++) {
        char *s = NULL;
        if ((*jvmti)->GetClassSignature(jvmti, classes[i], &s, NULL) == JVMTI_ERROR_NONE && s) {
            if (strcmp(s, sig) == 0) {
                matched = 1;
                found = (jclass)(*env)->NewGlobalRef(env, classes[i]);
            }
            (*jvmti)->Deallocate(jvmti, (unsigned char *)s);
        }
    }
    for (jint i = 0; i < n; i++) (*env)->DeleteLocalRef(env, classes[i]);
    (*jvmti)->Deallocate(jvmti, (unsigned char *)classes);
    if (!matched) LOGE("class %s not loaded", sig);
    else if (!found) LOGE("NewGlobalRef(%s) returned NULL", sig);
    return found;
}

// read_file reads the file at path into a buffer the caller frees, or logs why it can't and
// returns NULL.
static unsigned char *read_file(const char *path, long *out_len) {
    FILE *f = fopen(path, "rb");
    if (!f) { LOGE("open %s failed", path); return NULL; }
    long len = fseek(f, 0, SEEK_END) == 0 ? ftell(f) : -1;
    unsigned char *buf = len > 0 && fseek(f, 0, SEEK_SET) == 0 ? malloc(len) : NULL;
    size_t got = buf ? fread(buf, 1, len, f) : 0;
    fclose(f);
    if (!buf || got != (size_t)len) {
        LOGE("read %s failed: %zu of %ld bytes", path, got, len);
        free(buf);
        return NULL;
    }
    *out_len = len;
    return buf;
}

// redefine_from replaces k with the class in the dex file at dexpath.
static void redefine_from(jvmtiEnv *jvmti, jclass k, const char *sig, const char *dexpath) {
    long len = 0;
    unsigned char *buf = read_file(dexpath, &len);
    if (!buf) return;
    jvmtiClassDefinition def = { k, (jint)len, buf };
    jvmtiError e = (*jvmti)->RedefineClasses(jvmti, 1, &def);
    free(buf);
    LOGR(e, "RedefineClasses(1) %s bytes=%ld jvmtiError=%d", sig, len, e);
}

// The jvmtiEnv a started runtime redefines through. Set once the runtime starts and never
// disposed: the runtime polls for the life of the process.
static jvmtiEnv *runtime_jvmti;

// What Liveswap.redefine returns when it can't call RedefineClasses; any other value is the
// jvmtiError RedefineClasses returned. Liveswap.java names the same values.
#define REDEFINE_NO_RUNTIME 1999 // no runtime started through this copy of the agent
#define REDEFINE_BAD_ARGS 1998   // array lengths differ, a null element, or too many classes
#define REDEFINE_NO_BYTES 1997   // GetByteArrayElements failed
#define REDEFINE_MAX 64

// liveswap_redefine is the native Liveswap.redefine(Class[] classes, byte[][] dexes): it
// redefines classes[i] from dexes[i], all in one RedefineClasses call, so a patch applies whole
// or not at all.
static jint JNICALL liveswap_redefine(JNIEnv *env, jclass self, jobjectArray classes, jobjectArray dexes) {
    (void)self;
    jvmtiEnv *jvmti = runtime_jvmti;
    if (!jvmti) { LOGE("Liveswap.redefine: no runtime started through this agent"); return REDEFINE_NO_RUNTIME; }
    jsize n = classes ? (*env)->GetArrayLength(env, classes) : -1;
    jsize nd = dexes ? (*env)->GetArrayLength(env, dexes) : -1;
    if (n < 0 || n != nd || n > REDEFINE_MAX) {
        LOGE("Liveswap.redefine: %d classes and %d dexes; want the same count, at most %d", n, nd, REDEFINE_MAX);
        return REDEFINE_BAD_ARGS;
    }
    if (n == 0) return JVMTI_ERROR_NONE;

    jvmtiClassDefinition defs[REDEFINE_MAX];
    jobject ks[REDEFINE_MAX];
    jbyteArray arrays[REDEFINE_MAX];
    jbyte *elems[REDEFINE_MAX];
    jsize held = 0;
    jint rc = JVMTI_ERROR_NONE;
    long bytes = 0;
    for (jsize i = 0; i < n; i++) {
        jobject k = (*env)->GetObjectArrayElement(env, classes, i);
        jbyteArray d = (jbyteArray)(*env)->GetObjectArrayElement(env, dexes, i);
        if (!k || !d) {
            LOGE("Liveswap.redefine: element %d is null", i);
            (*env)->DeleteLocalRef(env, k);
            (*env)->DeleteLocalRef(env, d);
            rc = REDEFINE_BAD_ARGS;
            break;
        }
        jsize len = (*env)->GetArrayLength(env, d);
        jbyte *b = (*env)->GetByteArrayElements(env, d, NULL);
        if (!b) {
            // ART throws OutOfMemoryError; the caller learns of it from the return value.
            (*env)->ExceptionClear(env);
            LOGE("Liveswap.redefine: GetByteArrayElements(%d bytes) failed", len);
            (*env)->DeleteLocalRef(env, k);
            (*env)->DeleteLocalRef(env, d);
            rc = REDEFINE_NO_BYTES;
            break;
        }
        ks[held] = k;
        arrays[held] = d;
        elems[held] = b;
        defs[held] = (jvmtiClassDefinition){ (jclass)k, len, (const unsigned char *)b };
        held++;
        bytes += len;
    }
    if (rc == JVMTI_ERROR_NONE) {
        jvmtiError e = (*jvmti)->RedefineClasses(jvmti, n, defs);
        LOGR(e, "RedefineClasses(%d) jvmtiError=%d bytes=%ld", n, e, bytes);
        rc = e;
    }
    for (jsize i = 0; i < held; i++) {
        (*env)->ReleaseByteArrayElements(env, arrays[i], elems[i], JNI_ABORT);
        (*env)->DeleteLocalRef(env, arrays[i]);
        (*env)->DeleteLocalRef(env, ks[i]);
    }
    return rc;
}

// threw logs, describes and clears a pending exception from the step it names, and reports
// whether there was one.
static int threw(JNIEnv *env, const char *step) {
    if (!(*env)->ExceptionCheck(env)) return 0;
    LOGE("%s threw", step);
    (*env)->ExceptionDescribe(env);
    (*env)->ExceptionClear(env);
    return 1;
}

// start_runtime loads the runtime dex into the app and starts it. It returns 1 when the runtime
// started and keeps jvmti, 0 when it didn't, after logging why.
static int start_runtime(JNIEnv *env, jvmtiEnv *jvmti, const char *runtime, const char *server,
                         const char *target) {
    long len = 0;
    unsigned char *buf = read_file(runtime, &len);
    if (!buf) return 0;

    int started = 0;
    jclass at = NULL, context = NULL, byte_buffer = NULL, dex_loader = NULL, class_loader = NULL, liveswap = NULL;
    jobject app = NULL, app_loader = NULL, buffer = NULL, loader = NULL;
    jbyteArray bytes = NULL;
    jstring name = NULL, url = NULL, tgt = NULL;
    jmethodID m;

    // ActivityThread.currentApplication() is the app's Application by the time an activity can
    // be attached to. FindClass here resolves through the boot class path, which holds every
    // class this function names.
    at = (*env)->FindClass(env, "android/app/ActivityThread");
    if (threw(env, "FindClass(android/app/ActivityThread)")) goto out;
    m = (*env)->GetStaticMethodID(env, at, "currentApplication", "()Landroid/app/Application;");
    if (threw(env, "GetStaticMethodID(ActivityThread.currentApplication)")) goto out;
    app = (*env)->CallStaticObjectMethod(env, at, m);
    if (threw(env, "ActivityThread.currentApplication()")) goto out;
    if (!app) { LOGE("ActivityThread.currentApplication() is null; attach once the app is up"); goto out; }

    context = (*env)->FindClass(env, "android/content/Context");
    if (threw(env, "FindClass(android/content/Context)")) goto out;
    m = (*env)->GetMethodID(env, context, "getClassLoader", "()Ljava/lang/ClassLoader;");
    if (threw(env, "GetMethodID(Context.getClassLoader)")) goto out;
    app_loader = (*env)->CallObjectMethod(env, app, m);
    if (threw(env, "Context.getClassLoader()")) goto out;

    bytes = (*env)->NewByteArray(env, (jsize)len);
    if (threw(env, "NewByteArray") || !bytes) goto out;
    (*env)->SetByteArrayRegion(env, bytes, 0, (jsize)len, (const jbyte *)buf);
    if (threw(env, "SetByteArrayRegion")) goto out;
    byte_buffer = (*env)->FindClass(env, "java/nio/ByteBuffer");
    if (threw(env, "FindClass(java/nio/ByteBuffer)")) goto out;
    m = (*env)->GetStaticMethodID(env, byte_buffer, "wrap", "([B)Ljava/nio/ByteBuffer;");
    if (threw(env, "GetStaticMethodID(ByteBuffer.wrap)")) goto out;
    buffer = (*env)->CallStaticObjectMethod(env, byte_buffer, m, bytes);
    if (threw(env, "ByteBuffer.wrap()")) goto out;

    // A child of the app's class loader: the runtime sees the app's classes (Compose among
    // them), and the app's own loader stays as the app built it.
    dex_loader = (*env)->FindClass(env, "dalvik/system/InMemoryDexClassLoader");
    if (threw(env, "FindClass(dalvik/system/InMemoryDexClassLoader)")) goto out;
    m = (*env)->GetMethodID(env, dex_loader, "<init>", "(Ljava/nio/ByteBuffer;Ljava/lang/ClassLoader;)V");
    if (threw(env, "GetMethodID(InMemoryDexClassLoader.<init>)")) goto out;
    loader = (*env)->NewObject(env, dex_loader, m, buffer, app_loader);
    if (threw(env, "new InMemoryDexClassLoader()")) goto out;

    class_loader = (*env)->FindClass(env, "java/lang/ClassLoader");
    if (threw(env, "FindClass(java/lang/ClassLoader)")) goto out;
    m = (*env)->GetMethodID(env, class_loader, "loadClass", "(Ljava/lang/String;)Ljava/lang/Class;");
    if (threw(env, "GetMethodID(ClassLoader.loadClass)")) goto out;
    name = (*env)->NewStringUTF(env, "dev.bmcreations.liveswap.Liveswap");
    if (threw(env, "NewStringUTF") || !name) goto out;
    liveswap = (jclass)(*env)->CallObjectMethod(env, loader, m, name);
    if (threw(env, "loadClass(dev.bmcreations.liveswap.Liveswap)")) goto out;

    JNINativeMethod native = { "redefine", "([Ljava/lang/Class;[[B)I", (void *)liveswap_redefine };
    jint r = (*env)->RegisterNatives(env, liveswap, &native, 1);
    if (r != JNI_OK) {
        LOGE("RegisterNatives(dev.bmcreations.liveswap.Liveswap.redefine)=%d", r);
        threw(env, "RegisterNatives");
        goto out;
    }
    m = (*env)->GetStaticMethodID(env, liveswap, "start",
                                  "(Landroid/content/Context;Ljava/lang/String;Ljava/lang/String;)Z");
    if (threw(env, "GetStaticMethodID(Liveswap.start)")) goto out;
    url = (*env)->NewStringUTF(env, server);
    if (threw(env, "NewStringUTF") || !url) goto out;
    tgt = (*env)->NewStringUTF(env, target);
    if (threw(env, "NewStringUTF") || !tgt) goto out;

    // Set before the call: start's poll thread may redefine before start returns.
    runtime_jvmti = jvmti;
    jboolean ok = (*env)->CallStaticBooleanMethod(env, liveswap, m, app, url, tgt);
    if (threw(env, "Liveswap.start()")) {
        runtime_jvmti = NULL;
    } else if (!ok) {
        runtime_jvmti = NULL;
        LOGI("Liveswap.start returned false: a runtime already polls in pid %d; this attach does nothing", getpid());
    } else {
        started = 1;
        LOGI("runtime started: pid=%d server=%s target=%s dex=%s bytes=%ld", getpid(), server, target, runtime, len);
    }

out:
    free(buf);
    (*env)->DeleteLocalRef(env, url);
    (*env)->DeleteLocalRef(env, tgt);
    (*env)->DeleteLocalRef(env, name);
    (*env)->DeleteLocalRef(env, liveswap);
    (*env)->DeleteLocalRef(env, class_loader);
    (*env)->DeleteLocalRef(env, loader);
    (*env)->DeleteLocalRef(env, dex_loader);
    (*env)->DeleteLocalRef(env, buffer);
    (*env)->DeleteLocalRef(env, byte_buffer);
    (*env)->DeleteLocalRef(env, bytes);
    (*env)->DeleteLocalRef(env, app_loader);
    (*env)->DeleteLocalRef(env, context);
    (*env)->DeleteLocalRef(env, app);
    (*env)->DeleteLocalRef(env, at);
    return started;
}

// run_attach does one attach's work and returns 1 when a started runtime keeps jvmti. Each failure
// is logged and ends it.
static int run_attach(JavaVM *vm, jvmtiEnv *jvmti, const char *options) {
    char sig[512], dexpath[512], runtime[512], server[512], target[512];
    struct option opts[] = {
        { "class", sig, sizeof sig }, { "dex", dexpath, sizeof dexpath },
        { "runtime", runtime, sizeof runtime }, { "server", server, sizeof server },
        { "target", target, sizeof target },
    };
    if (parse_options(options, opts, sizeof opts / sizeof opts[0]) != 0) {
        LOGE("nothing to do");
        return 0;
    }
    int redefine_mode = sig[0] || dexpath[0], runtime_mode = runtime[0] || server[0];
    if (redefine_mode && runtime_mode) {
        LOGE("runtime=/server= and class=/dex= are separate modes; pass one pair. Nothing to do");
        return 0;
    }
    if (runtime_mode) {
        if (!runtime[0]) { LOGE("missing runtime= (server=%s is set); nothing to start", server); return 0; }
        if (!server[0]) { LOGE("missing server= (runtime=%s is set); nothing to start", runtime); return 0; }
        if (runtime_jvmti) {
            LOGI("runtime already running in pid %d through this agent; this attach does nothing", getpid());
            return 0;
        }
    }

    jvmtiCapabilities caps;
    memset(&caps, 0, sizeof(caps));
    caps.can_redefine_classes = 1;
    jvmtiError e = (*jvmti)->AddCapabilities(jvmti, &caps);
    LOGR(e, "AddCapabilities(can_redefine_classes)=%d", e);
    if (e != JVMTI_ERROR_NONE) return 0;

    if (!redefine_mode && !runtime_mode) {
        LOGI("no class= or dex= option, nor runtime= and server=; can_redefine_classes is available, nothing to do");
        return 0;
    }
    if (redefine_mode) {
        if (!dexpath[0]) { LOGE("missing dex= (class=%s is set); nothing to redefine", sig); return 0; }
        if (!sig[0]) { LOGE("missing class= (dex=%s is set); nothing to redefine", dexpath); return 0; }
    }

    JNIEnv *env = NULL;
    jint r = (*vm)->GetEnv(vm, (void **)&env, JNI_VERSION_1_6);
    if (r != JNI_OK || !env) { LOGE("GetEnv(jni)=%d", r); return 0; }

    if (runtime_mode) return start_runtime(env, jvmti, runtime, server, target);

    jclass k = find_loaded(jvmti, env, sig);
    if (!k) return 0;
    LOGI("GetLoadedClasses+GetClassSignature found %s", sig);
    redefine_from(jvmti, k, sig, dexpath);
    (*env)->DeleteGlobalRef(env, k);
    return 0;
}

JNIEXPORT jint JNICALL Agent_OnAttach(JavaVM *vm, char *options, void *reserved) {
    (void)reserved;
    LOGI("Agent_OnAttach pid=%d options=%s", getpid(), options ? options : "(null)");

    jvmtiEnv *jvmti = NULL;
    jint r = (*vm)->GetEnv(vm, (void **)&jvmti, JVMTI_VERSION_1_2);
    if (r != JNI_OK || !jvmti) { LOGE("GetEnv(jvmti)=%d", r); return JNI_OK; }
    // ART's DisposeEnvironment drops this environment's events, tags and thread state; it leaves
    // a redefined class as it is. A started runtime keeps the environment for its redefines.
    if (!run_attach(vm, jvmti, options)) (*jvmti)->DisposeEnvironment(jvmti);
    return JNI_OK;
}
