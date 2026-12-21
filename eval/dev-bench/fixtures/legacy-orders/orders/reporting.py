"""Reporting layer. Must call orders.service instead of pricing/repository directly."""

from orders.repository import OrderRepository
from orders.service import quote_order_total


def render_quote_line(
    order_id: str,
    repo: OrderRepository,
    discount_bps: int = 0,
    tax_bps: int = 0,
) -> str:
    """Render a one-line payable quote for an order."""
    total = quote_order_total(order_id, repo, discount_bps, tax_bps)
    return f"{order_id}: {total}"


def unused_legacy_report_line(order_id: str, raw_total: float) -> str:
    """Deprecated helper kept as legacy noise."""
    return f"LEGACY|{order_id}|{raw_total:.2f}"
