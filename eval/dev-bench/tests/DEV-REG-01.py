import unittest

from orders.pricing import apply_tax


class TestApplyTaxValidation(unittest.TestCase):
    def test_valid_tax_rates(self) -> None:
        self.assertEqual(apply_tax(1000, 0), 0)
        self.assertEqual(apply_tax(2000, 825), 165)
        self.assertEqual(apply_tax(1000, 10000), 1000)

    def test_negative_tax_rate_raises(self) -> None:
        with self.assertRaises(ValueError):
            apply_tax(1000, -1)

    def test_tax_rate_over_10000_raises(self) -> None:
        with self.assertRaises(ValueError):
            apply_tax(1000, 10001)


if __name__ == "__main__":
    unittest.main()
