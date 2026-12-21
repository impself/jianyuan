import unittest

from orders.formatting import parse_cents


class TestParseCents(unittest.TestCase):
    def test_standard_values(self) -> None:
        self.assertEqual(parse_cents("12.34"), 1234)
        self.assertEqual(parse_cents("$12.34"), 1234)
        self.assertEqual(parse_cents("0.05"), 5)
        self.assertEqual(parse_cents("42"), 4200)
        self.assertEqual(parse_cents("-$1.50"), -150)
        self.assertEqual(parse_cents("$-1.50"), -150)

    def test_invalid_values(self) -> None:
        for bad in ("", "abc", "$", "12.345", "12.", ".50", "1.2.3"):
            with self.subTest(bad=bad):
                with self.assertRaises(ValueError):
                    parse_cents(bad)


if __name__ == "__main__":
    unittest.main()
