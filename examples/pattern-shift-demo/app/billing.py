from app.http import Client

_billing = Client("billing")


def get_invoice(invoice_id):
    return _billing.get(f"/invoices/{invoice_id}")


def charge(customer_id, amount_cents):
    return _billing.post("/charges", {"customer": customer_id, "amount": amount_cents})
