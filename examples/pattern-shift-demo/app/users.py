from app.http_legacy import get_json, post_json


def get_users(item_id):
    return get_json(f"/users/{item_id}")


def create_users(payload):
    return post_json("/users", payload)
