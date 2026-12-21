"""Currency formatting utilities for integer cent values."""


def format_cents(cents: int) -> str:
    """Format integer cents as a dollar string, e.g. 1234 -> '$12.34'."""
    sign = "-" if cents < 0 else ""
    abs_cents = abs(cents)
    return f"{sign}${abs_cents // 100}.{abs_cents % 100:02d}"


def unused_legacy_csv_row(order_id: str, cents: int) -> str:
    """Deprecated CSV helper kept as legacy noise."""
    return f"{order_id},{cents / 100:.2f}"
