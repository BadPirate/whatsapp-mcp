"""edit_message and revoke_message ask the bridge to edit or delete a sent message."""
import asyncio
import os
import sys
from unittest.mock import MagicMock, patch

import pytest
import requests

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))

import whatsapp  # noqa: E402

CHAT = "100000000000001@lid"


@pytest.fixture(autouse=True)
def bridge_token(monkeypatch):
    monkeypatch.setattr(whatsapp, "BRIDGE_TOKEN", "t" * 32)


def answer(status, body):
    response = MagicMock(status_code=status, text=str(body))
    response.json.return_value = body
    return response


@patch("whatsapp.requests.post")
def test_edit_posts_the_new_text(post):
    post.return_value = answer(200, {"success": True, "message": "Message edited"})
    ok, msg = whatsapp.edit_message(CHAT, "M1", "fixed text")
    assert ok and msg == "Message edited"
    assert post.call_args[0][0].endswith("/edit")
    assert post.call_args[1]["json"] == {"chat_jid": CHAT, "message_id": "M1", "message": "fixed text"}


@patch("whatsapp.requests.post")
def test_revoke_posts_the_message(post):
    post.return_value = answer(200, {"success": True, "message": "Message deleted for everyone"})
    ok, _ = whatsapp.revoke_message(CHAT, "M1")
    assert ok
    assert post.call_args[0][0].endswith("/revoke")
    assert post.call_args[1]["json"] == {"chat_jid": CHAT, "message_id": "M1"}


@patch("whatsapp.requests.post")
def test_the_bridges_refusal_is_passed_on(post):
    post.return_value = answer(409, {"success": False, "message": "only your own messages can be edited"})
    ok, msg = whatsapp.edit_message(CHAT, "M1", "x")
    assert not ok and "own messages" in msg


@patch("whatsapp.requests.post")
def test_checked_before_the_bridge(post):
    assert not whatsapp.edit_message(CHAT, "M1", "  ")[0]
    assert not whatsapp.edit_message(CHAT, "", "x")[0]
    assert not whatsapp.revoke_message("12345", "M1")[0]
    post.assert_not_called()


@patch("whatsapp.requests.post", side_effect=requests.Timeout())
def test_timeout_says_to_check(post):
    ok, msg = whatsapp.revoke_message(CHAT, "M1")
    assert not ok and "check the chat" in msg


def test_tiers_are_stated(monkeypatch):
    """PCP reads edit as Write and revoke as Destructive from these hints."""
    monkeypatch.delenv("WHATSAPP_MCP_READ_ONLY", raising=False)
    sys.modules.pop("main", None)
    import main
    tools = {t.name: t for t in asyncio.run(main.mcp.list_tools())}
    edit, revoke = tools["edit_message"].annotations, tools["revoke_message"].annotations
    assert edit.read_only_hint is False and edit.destructive_hint is False
    assert revoke.read_only_hint is False and revoke.destructive_hint is True
