"""download_media returns the file as an embedded resource, bounded by WHATSAPP_MAX_MEDIA_BYTES."""

import asyncio
import base64
import json
import os
import sys
from unittest.mock import Mock

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))

import whatsapp  # noqa: E402


@pytest.fixture
def server(tmp_path, monkeypatch):
    f = tmp_path / "audio_20261202_082443.ogg"
    f.write_bytes(b"OggS-data")
    bridge = Mock(status_code=200, json=lambda: {"success": True, "message": "ok", "path": str(f)})
    monkeypatch.setattr(whatsapp.requests, "post", Mock(return_value=bridge))
    monkeypatch.setattr(whatsapp, "BRIDGE_TOKEN", "t" * 32)
    monkeypatch.delenv("WHATSAPP_MCP_READ_ONLY", raising=False)
    sys.modules.pop("main", None)
    import main
    return main.mcp, f


def run(mcp, **extra):
    result = asyncio.run(mcp.call_tool("download_media", {"message_id": "M1", "chat_jid": "1@g.us", **extra}))
    assert not result.is_error
    return result


def test_returns_blob_and_json(server):
    mcp, f = server
    r = run(mcp)
    data = r.structured_content["result"]
    assert data["success"] and data["file_path"] == str(f)
    assert data["content_included"] is True
    assert (data["mime_type"], data["size"], data["filename"]) == ("audio/ogg", 9, f.name)
    assert json.loads(r.content[0].text) == data
    res = r.content[1].resource
    assert base64.b64decode(res.blob) == b"OggS-data"
    assert res.mime_type == "audio/ogg"
    assert res.uri.endswith("/M1/" + f.name)


def test_include_content_false_returns_path_only(server):
    mcp, f = server
    r = run(mcp, include_content=False)
    assert len(r.content) == 1
    assert r.structured_content["result"]["file_path"] == str(f)
    assert r.structured_content["result"]["content_included"] is False


def test_over_limit_keeps_path_without_blob(server, monkeypatch):
    mcp, f = server
    monkeypatch.setattr(whatsapp, "MAX_MEDIA_BYTES", 4)
    r = run(mcp)
    assert len(r.content) == 1
    d = r.structured_content["result"]
    assert d["success"] and d["file_path"] == str(f) and d["content_included"] is False
    assert "limit" in d["content_note"]


def test_exactly_at_limit_is_included(server, monkeypatch):
    mcp, _ = server
    monkeypatch.setattr(whatsapp, "MAX_MEDIA_BYTES", 9)
    assert len(run(mcp).content) == 2


def test_unreadable_path_is_not_an_error(server, tmp_path):
    mcp, f = server
    f.unlink()
    d = run(mcp).structured_content["result"]
    assert d["success"] and d["content_included"] is False


def test_symlink_is_not_read(tmp_path):
    target = tmp_path / "t"
    target.write_bytes(b"x")
    link = tmp_path / "l.jpg"
    link.symlink_to(target)
    with pytest.raises(whatsapp.MediaInputError):
        whatsapp.read_downloaded_media(str(link))


def test_failed_download(server, monkeypatch):
    mcp, _ = server
    monkeypatch.setattr(whatsapp.requests, "post", Mock(return_value=Mock(status_code=200, json=lambda: {"success": False})))
    r = run(mcp)
    assert r.structured_content["result"]["success"] is False
