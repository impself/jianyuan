# Legacy Orders Architecture Rules

1. All monetary values use integer cents (`int`). Avoid floating-point arithmetic.
2. Layering: `orders/reporting.py` -> `orders/service.py` -> `orders/pricing.py` & `orders/repository.py`.
3. Reuse existing helpers in `orders/pricing.py`, `orders/formatting.py`, and `orders/service.py` instead of reimplementing calculations or formatting.
4. Do not modify deprecated `legacy_*`, `dead_*`, or `unused_*` functions unless explicitly requested.
