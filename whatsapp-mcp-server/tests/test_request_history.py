"""request_chat_history asks the bridge to fetch a chat's missing messages from the phone."""
from unittest.mock import MagicMock, patch

import pytest
import requests

import whatsapp


@pytest.fixture(autouse=True)
def bridge_token(monkeypatch):
    monkeypatch.setattr(whatsapp, "BRIDGE_TOKEN", "t" * 32)


def answer(status, body):
    response = MagicMock(status_code=status, text=str(body))
    response.json.return_value = body
    return response


@patch("whatsapp.requests.post")
def test_posts_the_chat_and_pages(post):
    post.return_value = answer(200, {"success": True, "message": "Asked the phone", "chat_jid": "100000000000001@lid",
                                     "anchor_message_id": "M9"})
    ok, body = whatsapp.request_chat_history("31600000001@s.whatsapp.net", pages=3, before_message_id="M9")
    assert ok and body["chat_jid"] == "100000000000001@lid"
    url = post.call_args[0][0]
    assert url.endswith("/backfill")
    assert post.call_args[1]["json"] == {"chat_jid": "31600000001@s.whatsapp.net", "pages": 3, "before_message_id": "M9"}
    assert post.call_args[1]["headers"]["X-Bridge-Token"] == "t" * 32


@patch("whatsapp.requests.post")
def test_no_anchor_by_default(post):
    post.return_value = answer(200, {"success": True, "message": "ok"})
    whatsapp.request_chat_history("100000000000001@lid")
    assert post.call_args[1]["json"] == {"chat_jid": "100000000000001@lid", "pages": 4}


@patch("whatsapp.requests.post")
def test_the_bridges_refusal_is_passed_on(post):
    post.return_value = answer(409, {"success": False, "message": "A backfill of this chat is already running"})
    ok, body = whatsapp.request_chat_history("100000000000001@lid")
    assert not ok and "already running" in body["message"]


@patch("whatsapp.requests.post", side_effect=requests.Timeout())
def test_timeout(post):
    ok, body = whatsapp.request_chat_history("100000000000001@lid")
    assert not ok and "Timed out" in body["message"]


@patch("whatsapp.requests.post")
def test_needs_a_jid(post):
    ok, body = whatsapp.request_chat_history("31600000001")
    assert not ok and "JID" in body["message"]
    post.assert_not_called()


@patch("whatsapp.requests.post")
def test_message_ids_are_sent(post):
    post.return_value = answer(200, {"success": True, "message": "ok", "asked_by_id": 1})
    ok, body = whatsapp.request_chat_history("100000000000001@lid", message_ids=[" M1 ", ""])
    assert ok and body["asked_by_id"] == 1
    assert post.call_args[1]["json"] == {"chat_jid": "100000000000001@lid", "pages": 4, "message_ids": ["M1"]}


@patch("whatsapp.requests.post")
def test_too_many_message_ids(post):
    ok, body = whatsapp.request_chat_history("100000000000001@lid", message_ids=[f"M{i}" for i in range(51)])
    assert not ok and "50" in body["message"]
    post.assert_not_called()
