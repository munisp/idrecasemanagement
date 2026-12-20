"""Who is told a decision letter is ready: the one who has to finalize it (2026-12-20: the Attorney was told while the
Nurse Reviewer had to finalize it, and the Attorney may not)."""
import os
import unittest
from unittest import mock

os.environ.setdefault("MINIO_ENDPOINT", "localhost:9000")
import main  # noqa: E402


class Conn:
    def __init__(self, review_type=None, coding=None):
        self.review_type, self.coding = review_type, coding

    def execute(self, sql, params=()):
        val = self.coding if "CODING_REVIEW_COMPLETE" in sql else self.review_type
        return mock.Mock(fetchone=lambda: (val,) if val is not None else None)


class LetterFinalizer(unittest.TestCase):
    def who(self, flags, **kw):
        with mock.patch.object(main, "features_for", return_value=flags):
            return main.letter_finalizer(Conn(**kw), "fl", "c1")

    def test_the_attorney_unless_the_setting_is_on(self):
        self.assertEqual(self.who({}, review_type="both"), "ATTORNEY")
        self.assertEqual(self.who({"nurse_finalizes": False}, review_type="medical"), "ATTORNEY")

    def test_the_nurse_when_there_is_a_medical_review(self):
        on = {"nurse_finalizes": True}
        for t in ("medical", "both"):
            self.assertEqual(self.who(on, review_type=t), "NURSE_PHYSICIAN")
        self.assertEqual(self.who(on, coding='delivered — {"clinical_requested": true}'), "NURSE_PHYSICIAN")

    def test_the_attorney_for_a_coding_only_case(self):
        on = {"nurse_finalizes": True}
        self.assertEqual(self.who(on), "ATTORNEY")
        self.assertEqual(self.who(on, review_type="coding", coding='{"clinical_requested":false}'), "ATTORNEY")


if __name__ == "__main__":
    unittest.main()
