from app.http_legacy import get_json


def get_product(sku):
    return get_json(f"/products/{sku}")


def list_warehouses():
    return get_json("/warehouses")
