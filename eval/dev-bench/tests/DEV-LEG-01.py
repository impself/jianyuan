import unittest

from orders.repository import Order, OrderItem
from orders.service import summarize_order


class TestSummarizeOrder(unittest.TestCase):
    def test_summary_with_discount_and_tax(self) -> None:
        order = Order(
            order_id="ORD-9",
            customer="Bob",
            items=[
                OrderItem(sku="X", unit_cents=1000, qty=2),
                OrderItem(sku="Y", unit_cents=500, qty=1),
            ],
        )
        # Line totals after 10% discount (1000 bps): 1800 + 450 = 2250
        # Tax at 8% (800 bps): 180; total: 2430 -> "$24.30"
        self.assertEqual(
            summarize_order(order, discount_bps=1000, tax_bps=800),
            {
                "subtotal_cents": 2250,
                "tax_cents": 180,
                "total_cents": 2430,
                "formatted_total": "$24.30",
            },
        )

    def test_empty_order(self) -> None:
        order = Order(order_id="ORD-0", customer="Eve", items=[])
        self.assertEqual(
            summarize_order(order),
            {
                "subtotal_cents": 0,
                "tax_cents": 0,
                "total_cents": 0,
                "formatted_total": "$0.00",
            },
        )


if __name__ == "__main__":
    unittest.main()
