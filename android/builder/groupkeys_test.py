"""Tests for groupkeys.changed_keys on small javap listings shaped like the Compose compiler's output.

  python3 -m unittest groupkeys_test   (from this directory)
"""
import unittest

import groupkeys as g

OUTER = "run/demo/MainKt"


def listing(*methods):
    """javap -c -p text: methods are (header, [instruction text, ...])."""
    out = ["Constant pool:", "{"]
    for header, insns in methods:
        out.append("  " + header)
        out.append("    Code:")
        out += [f"      {i * 3}: {x}" for i, x in enumerate(insns)]
        out.append("")
    out.append("}")
    return "\n".join(out)


def restartable(name, key, body, line=10):
    return (f"public static final void {name}(androidx.compose.runtime.Composer, int);", [
        f"ldc           #1                  // int {key}",
        "invokeinterface #2,  2            // InterfaceMethod androidx/compose/runtime/Composer.startRestartGroup:(I)Landroidx/compose/runtime/Composer;",
        f"ldc           #3                  // String run.demo.{name} (Main.kt:{line})",
        "invokestatic  #4                  // Method androidx/compose/runtime/ComposerKt.traceEventStart:(IIILjava/lang/String;)V",
    ] + body)


def wraps_items(key, cls):
    # The inlined items{} body: the key, then `new` of the content class, then composableLambdaInstance.
    return ("private static final kotlin.Unit Screen$lambda$1(androidx.compose.foundation.lazy.LazyListScope);", [
        "invokedynamic #9,  0              // InvokeDynamic #0:invoke:()Lkotlin/jvm/functions/Function1;",
        f"ldc_w         #5                  // int {key}",
        "iconst_1",
        f"new           #6                  // class {cls}",
        "dup",
        f"invokespecial #7                  // Method {cls}.\"<init>\":()V",
        "invokestatic  #8                  // Method androidx/compose/runtime/internal/ComposableLambdaKt.composableLambdaInstance:(IZLjava/lang/Object;)Landroidx/compose/runtime/internal/ComposableLambda;",
    ])


class ChangedKeys(unittest.TestCase):
    def run_pairs(self, files, pairs, history=None):
        real = g._javap
        g._javap = lambda p: files[p]
        exists = g.os.path.exists
        g.os.path.exists = lambda p: p in files
        try:
            return g.changed_keys(pairs, history)
        finally:
            g._javap, g.os.path.exists = real, exists

    def test_body_edit_sends_its_restart_key(self):
        old = listing(restartable("Header", 111, ['ldc #9 // String "Inbox"']), restartable("Bubble", 222, []))
        new = listing(restartable("Header", 111, ['ldc #9 // String "Mail"']), restartable("Bubble", 222, []))
        r = self.run_pairs({"o/MainKt.class": old, "n/MainKt.class": new}, [("o/MainKt.class", "n/MainKt.class")])
        self.assertEqual(r, {"keys": [111], "unresolved": [], "refuse": [], "refuseAt": []})

    def test_clinit_padding_after_a_wider_index_is_not_a_change(self):
        # javap pads the column after #N, so #99 -> #100 leaves one space fewer before the comment.
        old = listing(("static {};", ["ldc2_w        #99                 // long -16777216l",
                                      "putstatic     #101                // Field AvatarRed:J"]))
        new = listing(("static {};", ["ldc2_w        #100                // long -16777216l",
                                      "putstatic     #102               // Field AvatarRed:J"]))
        r = self.run_pairs({"o/MainKt.class": old, "n/MainKt.class": new}, [("o/MainKt.class", "n/MainKt.class")])
        self.assertEqual(r["refuse"], [])

    def test_spacing_inside_a_string_is_still_a_change(self):
        old = listing(restartable("Header", 111, ['ldc #9 // String "a  b"']))
        new = listing(restartable("Header", 111, ['ldc #9 // String "a b"']))
        r = self.run_pairs({"o/MainKt.class": old, "n/MainKt.class": new}, [("o/MainKt.class", "n/MainKt.class")])
        self.assertEqual(r["keys"], [111])

    def test_moved_lines_only_is_not_a_change(self):
        old = listing(restartable("Header", 111, [], line=10))
        new = listing(restartable("Header", 111, [], line=12))
        r = self.run_pairs({"o/MainKt.class": old, "n/MainKt.class": new}, [("o/MainKt.class", "n/MainKt.class")])
        self.assertEqual(r["keys"], [])
        self.assertEqual(r["unresolved"], [])

    def test_key_history_sends_every_key_the_method_had(self):
        h = {}
        v1 = listing(restartable("Header", 111, ['ldc #9 // String "a"']))
        v2 = listing(restartable("Header", 333, ['ldc #9 // String "a"']))  # key moved, code same
        v3 = listing(restartable("Header", 333, ['ldc #9 // String "b"']))
        files = {"1/MainKt.class": v1, "2/MainKt.class": v2, "3/MainKt.class": v3}
        self.assertEqual(self.run_pairs(files, [("1/MainKt.class", "2/MainKt.class")], h)["keys"], [])
        r = self.run_pairs(files, [("2/MainKt.class", "3/MainKt.class")], h)
        self.assertEqual(sorted(r["keys"]), [111, 333])

    def test_lambda_class_takes_the_key_its_outer_wraps_it_in(self):
        cls = OUTER + "$Screen$lambda$1$$inlined$items$default$4"
        base = cls.rsplit("/", 1)[-1]
        outer = listing(wraps_items(802480018, cls))
        inner_old = listing(("public final void invoke(java.lang.Object, androidx.compose.runtime.Composer, int);",
                             ['ldc #9 // String "x"']))
        inner_new = listing(("public final void invoke(java.lang.Object, androidx.compose.runtime.Composer, int);",
                             ['ldc #9 // String "y"']))
        files = {"o/MainKt.class": outer, "n/MainKt.class": outer,
                 f"o/{base}.class": inner_old, f"n/{base}.class": inner_new}
        r = self.run_pairs(files, [(f"o/{base}.class", f"n/{base}.class")])
        self.assertEqual(r, {"keys": [802480018], "unresolved": [], "refuse": [], "refuseAt": []})

    def test_initializer_change_is_refused(self):
        old = listing(("static {};", ["ldc2_w #1 // long 4278221567l"]))
        new = listing(("static {};", ["ldc2_w #1 // long 4294913365l"]))
        r = self.run_pairs({"o/MainKt.class": old, "n/MainKt.class": new}, [("o/MainKt.class", "n/MainKt.class")])
        self.assertEqual(r["refuse"], ["MainKt.<clinit>"])
        self.assertEqual(r["keys"], [])

    def test_refused_initializer_names_its_source_and_first_changed_line(self):
        # Two top-level vals on lines 5 and 6. Adding one on line 4 reports line 4; changing only
        # the second reports line 6, past the unchanged first.
        clinit = self.clinit
        old = clinit([(5, ["ldc2_w #1 // long 1l", "putstatic #2 // Field a:J"]),
                      (6, ["ldc2_w #3 // long 2l", "putstatic #4 // Field b:J"])])
        new = clinit([(4, ["ldc2_w #1 // long 9l", "putstatic #2 // Field c:J"]),
                      (6, ["ldc2_w #3 // long 1l", "putstatic #4 // Field a:J"]),
                      (7, ["ldc2_w #5 // long 3l", "putstatic #6 // Field b:J"])])
        r = self.run_pairs({"o/MainKt.class": old, "n/MainKt.class": new}, [("o/MainKt.class", "n/MainKt.class")])
        self.assertEqual(r["refuseAt"], [{"class": "MainKt", "source": "Main.kt", "line": 4}])
        same_start = clinit([(5, ["ldc2_w #1 // long 1l", "putstatic #2 // Field a:J"]),
                             (6, ["ldc2_w #3 // long 3l", "putstatic #4 // Field b:J"])])
        self.assertEqual(g.first_changed_line(old, same_start, "<clinit>"), 6)

    def test_new_companion_reports_the_line_after_its_unlined_setup(self):
        # Kotlin creates a new companion object before the initializer's first line entry, so the
        # first changed run has no line; the next run with one (the companion's val) is reported.
        old = self.clinit([(None, ["bipush 8", "putstatic #2 // Field $stable:I"])])
        new = self.clinit([(None, ["new #3 // class Main$Companion", "putstatic #4 // Field Companion:LMain$Companion;",
                                   "bipush 8", "putstatic #2 // Field $stable:I"]),
                           (30, ["ldc #5 // String Companion one", "putstatic #6 // Field badge:Ljava/lang/String;"])])
        self.assertEqual(g.first_changed_line(old, new, "<clinit>"), 30)

    @staticmethod
    def clinit(rows):
        # A javap listing of one static initializer; rows are (source line or None, insns).
        out = ['  Compiled from "Main.kt"', "{", "  static {};", "    Code:"]
        pc, table = 0, []
        for line, insns in rows:
            if line is not None:
                table.append(f"        line {line}: {pc}")
            for x in insns:
                out.append(f"      {pc}: {x}")
                pc += 3
        return "\n".join(out + ["      LineNumberTable:"] + table + ["}", 'SourceFile: "Main.kt"'])

    def test_initializer_without_a_line_table_still_refuses(self):
        old = listing(("static {};", ["iconst_1"]))
        new = listing(("static {};", ["iconst_2"]))
        r = self.run_pairs({"o/MainKt.class": old, "n/MainKt.class": new}, [("o/MainKt.class", "n/MainKt.class")])
        self.assertEqual(r["refuseAt"], [{"class": "MainKt", "source": None, "line": None}])

    def test_unplaced_code_is_reported_and_recomposes_the_class(self):
        old = listing(restartable("Header", 111, []), ("public static final int helper();", ["iconst_1"]))
        new = listing(restartable("Header", 111, []), ("public static final int helper();", ["iconst_2"]))
        r = self.run_pairs({"o/MainKt.class": old, "n/MainKt.class": new}, [("o/MainKt.class", "n/MainKt.class")])
        self.assertEqual(r["unresolved"], ["MainKt.helper"])
        self.assertEqual(r["keys"], [111])


if __name__ == "__main__":
    unittest.main()
