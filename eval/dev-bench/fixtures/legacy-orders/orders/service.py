"""Order service layer orchestrating pricing and formatting helpers."""

from orders.formatting import format_cents
from orders.pricing import apply_tax, calculate_line_total
from orders.repository import Order, OrderRepository


def compute_order_subtotal(order: Order, discount_bps: int = 0) -> int:
    """Return subtotal in cents for all line items in an order."""
    return sum(
        calculate_line_total(item.unit_cents, item.qty, discount_bps)
        for item in order.items
    )


def quote_order_total(
    order_id: str,
    repo: OrderRepository,
    discount_bps: int = 0,
    tax_bps: int = 0,
) -> str:
    """Return formatted payable total string for an existing order."""
    order = repo.get(order_id)
    subtotal = compute_order_subtotal(order, discount_bps)
    tax = apply_tax(subtotal, tax_bps)
    return format_cents(subtotal + tax)
