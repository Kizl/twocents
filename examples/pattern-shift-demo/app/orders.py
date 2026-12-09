from app.http_legacy import get_json, post_json


def get_orders(item_id):
    return get_json(f"/orders/{item_id}")


def create_orders(payload):
    return post_json("/orders", payload)
