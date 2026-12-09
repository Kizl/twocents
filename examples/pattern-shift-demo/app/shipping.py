from app.http_legacy import get_json, post_json


def get_shipping(item_id):
    return get_json(f"/shipping/{item_id}")


def create_shipping(payload):
    return post_json("/shipping", payload)
