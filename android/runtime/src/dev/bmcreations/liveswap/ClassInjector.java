package dev.bmcreations.liveswap;

import android.content.Context;
import android.util.Log;
import dalvik.system.BaseDexClassLoader;
import java.io.File;
import java.io.FileOutputStream;
import java.lang.reflect.Field;
import java.lang.reflect.Method;

/**
 * RedefineClasses cannot add a class, but an edited function often brings new ones (d8 names a
 * desugared lambda Foo$0, which the installed APK does not have). Those go in through the app
 * class loader's own dex path, so a redefined class that refers to them resolves them like any
 * other. Plain reflection on pathList/addDexPath, which the platform lists as unsupported rather
 * than blocked. A port of ClassInjector.kt.
 */
final class ClassInjector {
    private ClassInjector() {}

    /** Adds the dex to the app's class loader. The file must be read-only before ART loads it (API 34+). */
    static boolean inject(Context context, String name, byte[] dex) {
        try {
            File dir = new File(context.getCodeCacheDir(), "liveswap-inject");
            dir.mkdirs();
            File f = new File(dir, System.nanoTime() + ".dex");
            FileOutputStream out = new FileOutputStream(f);
            try {
                out.write(dex);
            } finally {
                out.close();
            }
            f.setReadOnly();
            BaseDexClassLoader loader = (BaseDexClassLoader) context.getClassLoader();
            Field pathListField = BaseDexClassLoader.class.getDeclaredField("pathList");
            pathListField.setAccessible(true);
            Object pathList = pathListField.get(loader);
            Method add = pathList.getClass().getDeclaredMethod("addDexPath", String.class, File.class);
            add.setAccessible(true);
            add.invoke(pathList, f.getAbsolutePath(), null);
            Log.i(Liveswap.TAG, "injected " + name);
            return true;
        } catch (Throwable t) {
            Log.e(Liveswap.TAG, "inject " + name + " failed", t);
            return false;
        }
    }
}
