import os, shutil, tempfile, unittest

import patched


class LiveTest(unittest.TestCase):
    def setUp(self):
        self.root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.root)

    def build(self, seq, text, applied):
        """Record patch seq built from Cases.swift = text, as watch.py does after publishing it."""
        keep = set(patched.live(self.root, applied))
        patched.record(self.root, seq, {"App/Cases.swift": text.encode()}, keep)

    def previous(self, applied):
        out = []
        for p in patched.previous(self.root, patched.live(self.root, applied), "App/Cases.swift"):
            with open(p) as f:
                out.append(f.read())
        return out

    def test_confirmed_patch_and_later_ones_stay_live(self):
        self.build(10, "a", applied=0)
        self.build(11, "b", applied=10)
        # 11 was published but the app never reported it (a 504, or a retry's refused first
        # attempt): it may or may not be loaded, so both it and 10 count.
        self.assertEqual(self.previous(applied=10), ["a", "b"])
        self.build(12, "c", applied=11)
        self.assertEqual(patched.seqs(self.root), [11, 12], "10 is older than the last confirmed patch")
        self.assertEqual(self.previous(applied=12), ["c"])

    def test_a_revert_built_but_never_loaded_is_still_replaced(self):
        # 10 replaced a member; 11 put it back but the app never loaded 11. The next build must
        # still hand liveswap-thunk 10's text, so the member is emitted again.
        self.build(10, "edited", applied=0)
        self.build(11, "baseline", applied=10)
        self.assertIn("edited", self.previous(applied=10))

    def test_by_hand_only_the_newest_counts(self):
        self.build(10, "a", applied=None)
        self.build(11, "b", applied=None)
        self.assertEqual(self.previous(applied=None), ["b"])
        self.build(12, "c", applied=None)
        self.assertEqual(patched.seqs(self.root), [11, 12])

    def test_nothing_confirmed_keeps_everything(self):
        self.build(10, "a", applied=0)
        self.build(11, "b", applied=0)
        self.assertEqual(self.previous(applied=0), ["a", "b"])

    def test_empty(self):
        self.assertEqual(patched.live(os.path.join(self.root, "none"), 3), [])


class MergeTokensTest(unittest.TestCase):
    def test_a_type_tokened_in_its_only_file(self):
        self.assertEqual(patched.merge_tokens({"A.swift": (["App.A", "App.B"], ["App.A"])}), ["App.A"])

    def test_a_type_another_file_did_not_token(self):
        # A.swift edits App.A's body; A+X.swift edits a helper of App.A.
        self.assertEqual(patched.merge_tokens({"A.swift": (["App.A"], ["App.A"]),
                                               "A+X.swift": (["App.A"], [])}), [])

    def test_tokened_in_every_file(self):
        self.assertEqual(patched.merge_tokens({"A.swift": (["App.A"], ["App.A"]),
                                               "B.swift": (["App.B", "App.A"], ["App.B", "App.A"])}), ["App.A", "App.B"])


class MergeDigestsTest(unittest.TestCase):
    def test_one_file_keeps_its_digest(self):
        self.assertEqual(patched.merge_digests({"A.swift": {"App.A": "1"}, "B.swift": {"App.B": "2"}}),
                         {"App.A": "1", "App.B": "2"})

    def test_a_type_in_two_files_changes_with_either(self):
        both = patched.merge_digests({"A.swift": {"App.A": "1"}, "A+X.swift": {"App.A": "2"}})["App.A"]
        self.assertNotIn(both, ("1", "2"))
        self.assertNotEqual(both, patched.merge_digests({"A.swift": {"App.A": "1"}, "A+X.swift": {"App.A": "3"}})["App.A"])
        self.assertEqual(both, patched.merge_digests({"A+X.swift": {"App.A": "2"}, "A.swift": {"App.A": "1"}})["App.A"],
                         "file order doesn't matter")

    def test_empty(self):
        self.assertEqual(patched.merge_digests({}), {})


if __name__ == "__main__":
    unittest.main()
