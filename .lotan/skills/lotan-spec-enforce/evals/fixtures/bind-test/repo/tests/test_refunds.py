def test_refund_request_accepted(client):
    resp = client.post("/refunds", json={"charge_id": "ch_settled_1"})
    assert resp.status_code == 202
    assert "refund_id" in resp.json()
