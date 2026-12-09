from app.http_legacy import get_json, post_json


def get_notifications(item_id):
    return get_json(f"/notifications/{item_id}")


def create_notifications(payload):
    return post_json("/notifications", payload)
