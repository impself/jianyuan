import unittest

from orders.formatting import format_cents
from orders.pricing import apply_tax, calculate_line_total
from orders.reporting import render_quote_line
from orders.repository import Order, OrderItem, OrderRepository
from orders.service import compute_order_subtotal, quote_order_total


class OrdersBaselineTest(unittest.TestCase):
    def setUp(self) -> None:
        self.order = Order(
            order_id="ORD-1",
            customer="Alice",
            items=[
                OrderItem(sku="A", unit_cents=1000, qty=2),
                OrderItem(sku="B", unit_cents=550, qty=1),
            ],
        )
        self.repo = OrderRepository({"ORD-1": self.order})

    def test_line_total_and_tax(self) -> None:
        self.assertEqual(calculate_line_total(1000, 2, 1000), 1800)
        self.assertEqual(apply_tax(2000, 800), 160)

    def test_format_cents(self) -> None:
        self.assertEqual(format_cents(1234), "$12.34")
        self.assertEqual(format_cents(-50), "-$0.50")

    def test_service_and_reporting(self) -> None:
        self.assertEqual(compute_order_subtotal(self.order, 0), 2550)
        self.assertEqual(quote_order_total("ORD-1", self.repo, 0, 1000), "$28.05")
        self.assertEqual(render_quote_line("ORD-1", self.repo, 0, 1000), "ORD-1: $28.05")


if __name__ == "__main__":
    unittest.main()
