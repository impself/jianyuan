import unittest

from orders.repository import Order, OrderItem, OrderRepository
from orders.reporting import render_order_summary


class TestRenderOrderSummary(unittest.TestCase):
    def test_summary_line(self) -> None:
        order = Order(
            order_id="ORD-7",
            customer="Carol",
            items=[OrderItem(sku="K", unit_cents=1500, qty=2)],
        )
        repo = OrderRepository({"ORD-7": order})
        # subtotal = 3000, 10% discount = 2700, 5% tax = 135, total = 2835 -> "$28.35"
        self.assertEqual(
            render_order_summary("ORD-7", repo, discount_bps=1000, tax_bps=500),
            "ORD-7 | subtotal=$27.00 | tax=$1.35 | total=$28.35",
        )

    def test_missing_order_raises(self) -> None:
        repo = OrderRepository()
        with self.assertRaises(KeyError):
            render_order_summary("MISSING", repo)


if __name__ == "__main__":
    unittest.main()
