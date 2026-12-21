"""In-memory order repository."""

from dataclasses import dataclass


@dataclass(frozen=True)
class OrderItem:
    sku: str
    unit_cents: int
    qty: int


@dataclass(frozen=True)
class Order:
    order_id: str
    customer: str
    items: list[OrderItem]


class OrderRepository:
    """Simple repository layer separating storage access from services."""

    def __init__(self, orders: dict[str, Order] | None = None) -> None:
        self._orders: dict[str, Order] = dict(orders) if orders else {}

    def get(self, order_id: str) -> Order:
        if order_id not in self._orders:
            raise KeyError(f"order not found: {order_id}")
        return self._orders[order_id]

    def save(self, order: Order) -> None:
        self._orders[order.order_id] = order
