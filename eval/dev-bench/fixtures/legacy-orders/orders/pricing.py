"""Order pricing helpers and legacy deprecated routines."""


def calculate_line_total(unit_cents: int, qty: int, discount_bps: int = 0) -> int:
    """Compute a line subtotal in integer cents after basis-point discount."""
    if unit_cents < 0:
        raise ValueError("unit_cents must be non-negative")
    if qty < 0:
        raise ValueError("qty must be non-negative")
    if discount_bps < 0 or discount_bps > 10_000:
        raise ValueError("discount_bps must be between 0 and 10000")
    gross = unit_cents * qty
    discount = (gross * discount_bps) // 10_000
    return gross - discount


def apply_tax(cents: int, tax_bps: int) -> int:
    """Return tax amount in integer cents for the given taxable base."""
    if cents < 0:
        raise ValueError("cents must be non-negative")
    return (cents * tax_bps) // 10_000


def legacy_calc_total_v1(items: list[tuple[float, int]]) -> float:
    """Deprecated float-based calculator kept for historical compatibility."""
    total = 0.0
    for price, qty in items:
        total += price * qty
    return round(total, 2)


def dead_format_invoice(order_id: str, amount: float) -> str:
    """Unreferenced legacy helper that should not be reused or modified."""
    return f"INV-{order_id}:{amount:.2f}"
