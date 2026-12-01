// A long-lived compiler for one Gradle module, started by watch.py --once. It keeps the Kotlin
// compiler and D8 loaded in one JVM so a patch for a few edited files compiles in well under a
// second instead of a Gradle run. It never writes into Gradle's outputs: compiles go to a dir the
// caller names, and watch.py falls back to Gradle whenever this answers "fail" or is not running.
//
// Run as a single-file source program against the module's own Kotlin compiler classpath (from
// Gradle's debug log) plus d8.jar:
//
//   java -Dkotlin.environment.keepalive=true -cp <compiler cp>:<d8.jar> Warm.java \
//        <socket> <args file> <android.jar> <idle minutes> [<verify file> <gradle classes dir> <source>...]
//
// With the verify arguments it runs a verify (below) and then warm-up compiles and dexes of those
// sources in the background, until the first request.
// <args file> holds the module's compiler arguments, one per line, without -d and the sources.
// The socket takes one request per connection: an op line, its argument lines, then a blank line.
//
//   compile <out dir> <source>...           ok | fail + compiler messages
//   abi <old.class>\t<new.class>...          ok + the new paths whose ABI differs
//   dex <out dir> <seq> <classpath dir> <min API> <class file>...
//                                           ok + "<class name>\t<dex file>" per dex
//   verify <result file> <gradle classes dir> <source>...
//                                           compiles the sources and byte-compares every class with
//                                           Gradle's; writes "ok <n>" or "mismatch ..." to the file
//   quit
import com.android.tools.r8.*;
import java.io.*;
import java.net.StandardProtocolFamily;
import java.net.UnixDomainSocketAddress;
import java.nio.channels.*;
import java.nio.charset.StandardCharsets;
import java.nio.file.*;
import java.nio.file.attribute.PosixFilePermissions;
import java.util.*;
import java.util.concurrent.atomic.AtomicLong;
import org.jetbrains.kotlin.cli.common.ExitCode;
import org.jetbrains.kotlin.cli.jvm.K2JVMCompiler;
import org.jetbrains.org.objectweb.asm.*;

public class Warm {
  static List<String> baseArgs;
  static Path androidJar;
  static final java.util.concurrent.locks.ReentrantLock lock = new java.util.concurrent.locks.ReentrantLock(true);
  // When a request last arrived or was answered. Warm-up rounds run only after this has been quiet
  // for WARMUP_QUIET_MS, so none starts between the requests of one apply.
  static final AtomicLong lastUse = new AtomicLong(System.currentTimeMillis());
  // Compile times for one file kept falling for about 20 back-to-back rounds (2.7 s, 0.83 s, 0.47 s
  // by round 4, 0.33 s by 10, about 0.28 s from 20) on Kotlin 2.4. An apply counts toward the JIT
  // warm-up too, but not toward this cap.
  static final int WARMUP_ROUNDS = 20;
  static final long WARMUP_QUIET_MS = 1500;
  // Warm-up dexes only exercise D8; an apply's dex request carries the app's own min API.
  static final int WARMUP_MIN_API = 29;

  public static void main(String[] a) throws Exception {
    Path sock = Paths.get(a[0]);
    baseArgs = Files.readAllLines(Paths.get(a[1]));
    androidJar = Paths.get(a[2]);
    long idleMs = Long.parseLong(a[3]) * 60_000L;
    if (Files.exists(sock)) {
      try (SocketChannel c = SocketChannel.open(UnixDomainSocketAddress.of(sock))) {
        System.err.println("another daemon answers on " + sock);
        return;
      } catch (IOException stale) {
        Files.deleteIfExists(sock);
      }
    }
    ServerSocketChannel server = ServerSocketChannel.open(StandardProtocolFamily.UNIX);
    server.bind(UnixDomainSocketAddress.of(sock));
    Files.setPosixFilePermissions(sock, PosixFilePermissions.fromString("rw-------"));
    Runtime.getRuntime().addShutdownHook(new Thread(() -> {
      try { Files.deleteIfExists(sock); } catch (IOException ignored) {}
    }));
    Thread idle = new Thread(() -> {
      while (true) {
        try { Thread.sleep(30_000); } catch (InterruptedException e) { return; }
        if (System.currentTimeMillis() - lastUse.get() > idleMs) {
          System.err.println("idle, exiting");
          System.exit(0);
        }
      }
    });
    idle.setDaemon(true);
    idle.start();
    System.err.println("listening on " + sock);
    if (a.length > 6) {
      // The start-up check, then throwaway compiles and dexes of the same files: the JIT needs many
      // rounds for the compiler and D8 alike, and paying them here keeps them out of the first
      // applies. Each holds the fair lock and starts only once no request has come for
      // WARMUP_QUIET_MS, so an apply waiting on the check goes first, and one that lands mid-round
      // waits for that round only. Rounds go on between applies until WARMUP_ROUNDS have run.
      Path verifyFile = Paths.get(a[4]), gradleDir = Paths.get(a[5]);
      List<String> sources = new ArrayList<>(Arrays.asList(a).subList(6, a.length));
      Thread warm = new Thread(() -> {
        lock.lock();
        try {
          long t0 = System.nanoTime();
          try {
            verify(verifyFile, gradleDir, sources);
          } catch (Throwable t) {
            try { Files.writeString(verifyFile, "fail " + t + "\n"); } catch (IOException ignored) {}
          }
          System.err.printf("start-up verify %d ms: %s", (System.nanoTime() - t0) / 1_000_000, readQuiet(verifyFile));
          // A prewarm returns on the verdict and the apply waiting on it follows at once.
          lastUse.set(System.currentTimeMillis());
        } finally {
          lock.unlock();
        }
        for (int i = 0; i < WARMUP_ROUNDS; ) {
          long quiet = System.currentTimeMillis() - lastUse.get();
          if (quiet < WARMUP_QUIET_MS) {
            try { Thread.sleep(WARMUP_QUIET_MS - quiet); } catch (InterruptedException e) { return; }
            continue;
          }
          long ms, dexMs;
          lock.lock();
          Path tmp = null, dexOut = null;
          try {
            if (System.currentTimeMillis() - lastUse.get() < WARMUP_QUIET_MS) continue;  // a request ran meanwhile
            tmp = Files.createTempDirectory("liveswap-warmup");
            dexOut = Files.createTempDirectory("liveswap-warmup-dex");
            long t0 = System.nanoTime();
            String msgs = compile(tmp, sources);
            ms = (System.nanoTime() - t0) / 1_000_000;
            if (msgs != null) return;
            List<String> classFiles = new ArrayList<>();
            try (var w = Files.walk(tmp)) {
              w.filter(p -> p.toString().endsWith(".class")).forEach(p -> classFiles.add(p.toString()));
            }
            t0 = System.nanoTime();
            dex(dexOut, "warmup", gradleDir, WARMUP_MIN_API, classFiles);
            dexMs = (System.nanoTime() - t0) / 1_000_000;
          } catch (Exception e) {
            return;
          } finally {
            try {
              if (tmp != null) deleteTree(tmp);
              if (dexOut != null) deleteTree(dexOut);
            } catch (IOException ignored) {}
            lock.unlock();
          }
          System.err.printf("warm-up %d: compile %d ms, dex %d ms%n", i, ms, dexMs);
          i++;
        }
      });
      warm.setDaemon(true);
      warm.start();
    }
    while (true) {
      try (SocketChannel c = server.accept()) {
        lastUse.set(System.currentTimeMillis());
        BufferedReader in = new BufferedReader(new InputStreamReader(Channels.newInputStream(c), StandardCharsets.UTF_8));
        List<String> req = new ArrayList<>();
        for (String l; (l = in.readLine()) != null && !l.isEmpty(); ) req.add(l);
        if (req.isEmpty()) continue;
        String resp;
        long t0 = System.nanoTime();
        lock.lock();
        long locked = System.nanoTime();
        try {
          resp = handle(req);
        } catch (Throwable t) {
          StringWriter sw = new StringWriter();
          t.printStackTrace(new PrintWriter(sw));
          resp = "fail\n" + sw;
        } finally {
          lock.unlock();
        }
        // The wait is for a warm-up round (or another request) holding the lock.
        System.err.printf("%s %d ms, waited %d ms%n", req.get(0), (System.nanoTime() - locked) / 1_000_000,
            (locked - t0) / 1_000_000);
        if (resp == null) {
          System.exit(0);
        }
        try {
          OutputStream out = Channels.newOutputStream(c);
          out.write(resp.getBytes(StandardCharsets.UTF_8));
          out.flush();
        } catch (IOException gone) {
          // The caller stopped waiting (verify, or a timeout); the work is done either way.
        }
        lastUse.set(System.currentTimeMillis());
      }
    }
  }

  static String handle(List<String> req) throws Exception {
    List<String> rest = req.subList(1, req.size());
    switch (req.get(0)) {
      case "compile": {
        String msgs = compile(Paths.get(rest.get(0)), rest.subList(1, rest.size()));
        return msgs == null ? "ok\n" : "fail\n" + msgs;
      }
      case "abi": {
        StringBuilder sb = new StringBuilder("ok\n");
        for (String pair : rest) {
          String[] p = pair.split("\t", 2);
          if (!abi(Paths.get(p[0])).equals(abi(Paths.get(p[1])))) sb.append(p[1]).append('\n');
        }
        return sb.toString();
      }
      case "dex":
        return "ok\n" + dex(Paths.get(rest.get(0)), rest.get(1), Paths.get(rest.get(2)), Integer.parseInt(rest.get(3)),
            rest.subList(4, rest.size()));
      case "verify":
        verify(Paths.get(rest.get(0)), Paths.get(rest.get(1)), rest.subList(2, rest.size()));
        return "ok\n";
      case "javap": {
        // groupkeys.py reads javap text. Running the JDK's javap here skips a JVM start per apply.
        java.util.spi.ToolProvider javap = java.util.spi.ToolProvider.findFirst("javap").orElse(null);
        if (javap == null) return "fail\nno javap in this JDK\n";
        StringWriter out = new StringWriter(), err = new StringWriter();
        List<String> a = new ArrayList<>(List.of("-c", "-p", "-v"));
        a.addAll(rest);
        int rc = javap.run(new PrintWriter(out), new PrintWriter(err), a.toArray(new String[0]));
        return rc == 0 ? "ok\n" + out : "fail\n" + err;
      }
      case "quit":
        return null;
      default:
        return "fail\nunknown op " + req.get(0) + "\n";
    }
  }

  /** Compiles sources into out (emptied first). Returns null on success, else the compiler's messages. */
  static String compile(Path out, List<String> sources) throws IOException {
    deleteTree(out);
    Files.createDirectories(out);
    List<String> args = new ArrayList<>(baseArgs);
    args.add("-d");
    args.add(out.toString());
    args.addAll(sources);
    ByteArrayOutputStream buf = new ByteArrayOutputStream();
    ExitCode rc;
    try (PrintStream ps = new PrintStream(buf, true, StandardCharsets.UTF_8)) {
      rc = new K2JVMCompiler().exec(ps, args.toArray(new String[0]));
    }
    return rc == ExitCode.OK ? null : buf.toString(StandardCharsets.UTF_8);
  }

  static void verify(Path result, Path gradleDir, List<String> sources) throws IOException {
    Path tmp = Files.createTempDirectory("liveswap-verify");
    String verdict;
    try {
      String msgs = compile(tmp, sources);
      if (msgs != null) {
        verdict = "fail " + msgs.replace('\n', ' ');
      } else {
        List<String> bad = new ArrayList<>();
        int n = 0;
        try (var w = Files.walk(tmp)) {
          for (Path p : (Iterable<Path>) w.filter(x -> x.toString().endsWith(".class"))::iterator) {
            n++;
            Path g = gradleDir.resolve(tmp.relativize(p).toString());
            if (!Files.exists(g) || !Arrays.equals(Files.readAllBytes(p), Files.readAllBytes(g))) {
              bad.add(tmp.relativize(p).toString());
            }
          }
        }
        verdict = n == 0 ? "fail no classes" : bad.isEmpty() ? "ok " + n : "mismatch " + String.join(" ", bad);
      }
    } finally {
      deleteTree(tmp);
    }
    Path t = result.resolveSibling(result.getFileName() + ".tmp");
    Files.writeString(t, verdict + "\n");
    Files.move(t, result, StandardCopyOption.REPLACE_EXISTING, StandardCopyOption.ATOMIC_MOVE);
  }

  /** One dex per class, as RedefineClasses wants; files are named <seq>-<i>.dex in descriptor order. */
  static String dex(Path out, String seq, Path classpath, int minApi, List<String> classFiles) throws Exception {
    Map<String, byte[]> dexes = Collections.synchronizedMap(new TreeMap<>());
    List<Path> program = new ArrayList<>();
    for (String f : classFiles) program.add(Paths.get(f));
    D8Command cmd = D8Command.builder()
        .addProgramFiles(program)
        .addLibraryFiles(androidJar)
        .addClasspathResourceProvider(DirectoryClassFileProvider.fromDirectory(classpath))
        .setMinApiLevel(minApi)
        .setMode(CompilationMode.DEBUG)
        .setProgramConsumer(new DexFilePerClassFileConsumer() {
          @Override
          public void accept(String primary, ByteDataView data, Set<String> descriptors, DiagnosticsHandler h) {
            dexes.put(primary, data.copyByteData());
          }
          @Override
          public boolean combineSyntheticClassesWithPrimaryClass() { return false; }
          @Override
          public void finished(DiagnosticsHandler h) {}
        })
        .build();
    D8.run(cmd);
    StringBuilder sb = new StringBuilder();
    int i = 0;
    for (Map.Entry<String, byte[]> e : dexes.entrySet()) {
      String fn = seq + "-" + i++ + ".dex";
      Files.write(out.resolve(fn), e.getValue());
      String d = e.getKey();
      sb.append(d.substring(1, d.length() - 1).replace('/', '.')).append('\t').append(fn).append('\n');
    }
    return sb.toString();
  }

  /** What other classes compile against: the header, the non-private members, Kotlin metadata. */
  static String abi(Path p) throws IOException {
    StringBuilder sb = new StringBuilder();
    new ClassReader(Files.readAllBytes(p)).accept(new ClassVisitor(Opcodes.ASM9) {
      @Override
      public void visit(int v, int acc, String name, String sig, String sup, String[] ifs) {
        sb.append("C ").append(acc).append(' ').append(name).append(' ').append(sig).append(' ').append(sup)
            .append(' ').append(Arrays.toString(ifs)).append('\n');
      }
      @Override
      public FieldVisitor visitField(int acc, String name, String desc, String sig, Object value) {
        if ((acc & Opcodes.ACC_PRIVATE) == 0) {
          sb.append("F ").append(acc).append(' ').append(name).append(' ').append(desc).append(' ').append(sig)
              .append(' ').append(value).append('\n');
        }
        return null;
      }
      @Override
      public MethodVisitor visitMethod(int acc, String name, String desc, String sig, String[] ex) {
        if ((acc & Opcodes.ACC_PRIVATE) == 0) {
          sb.append("M ").append(acc).append(' ').append(name).append(' ').append(desc).append(' ').append(sig)
              .append(' ').append(Arrays.toString(ex)).append('\n');
        }
        return null;
      }
      @Override
      public void visitInnerClass(String name, String outer, String inner, int acc) {
        sb.append("I ").append(name).append(' ').append(outer).append(' ').append(inner).append(' ').append(acc).append('\n');
      }
      @Override
      public AnnotationVisitor visitAnnotation(String desc, boolean visible) {
        if (!desc.equals("Lkotlin/Metadata;")) return null;
        sb.append("A\n");
        return new AnnotationVisitor(Opcodes.ASM9) {
          @Override
          public void visit(String name, Object value) {
            sb.append(' ').append(name).append('=');
            if (value instanceof int[]) sb.append(Arrays.toString((int[]) value));
            else sb.append(value);
            sb.append('\n');
          }
          @Override
          public AnnotationVisitor visitArray(String name) {
            sb.append(' ').append(name).append("=[\n");
            return this;
          }
        };
      }
    }, ClassReader.SKIP_CODE | ClassReader.SKIP_DEBUG | ClassReader.SKIP_FRAMES);
    return sb.toString();
  }

  static String readQuiet(Path p) {
    try { return Files.readString(p); } catch (IOException e) { return "?\n"; }
  }

  static void deleteTree(Path p) throws IOException {
    if (!Files.exists(p)) return;
    try (var w = Files.walk(p)) {
      for (Path x : (Iterable<Path>) w.sorted(Comparator.reverseOrder())::iterator) Files.delete(x);
    }
  }
}
