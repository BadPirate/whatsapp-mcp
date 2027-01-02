import base64
import os
import tempfile
import unittest
from unittest.mock import Mock, patch

import whatsapp

PNG = b"\x89PNG\r\n\x1a\n" + b"x" * 64
B64 = base64.b64encode(PNG).decode()


class SendAlbumTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.media = os.path.join(tmp.name, "media")
        self.spool = os.path.join(tmp.name, "spool")
        os.mkdir(self.media)
        self.photo = os.path.join(self.media, "a.jpg")
        with open(self.photo, "wb") as f:
            f.write(b"jpg")
        self.answer = Mock(status_code=200, json=lambda: {
            "success": True, "message": "ok", "message_id": "A", "message_ids": ["B", "C", "D"]})

        def post(url, json, headers, timeout):
            self.url, self.payload = url, json
            self.contents = []
            for path in json["media_paths"]:
                with open(path, "rb") as f:
                    self.contents.append(f.read())
            return self.answer

        self.post = Mock(side_effect=post)
        for p in (
            patch.object(whatsapp, "MEDIA_DIR", self.media),
            patch.object(whatsapp, "SPOOL_DIR", self.spool),
            patch.object(whatsapp, "BRIDGE_TOKEN", "t" * 32),
            patch.object(whatsapp.requests, "post", self.post),
        ):
            p.start()
            self.addCleanup(p.stop)

    def spooled(self):
        return os.listdir(self.spool) if os.path.isdir(self.spool) else []

    def test_paths_and_base64_are_sent_in_order_and_cleaned_up(self):
        same_name = {"media_base64": B64, "filename": "p.png"}
        ok, answer = whatsapp.send_album("123", [same_name, {"media_path": self.photo}, same_name], "hi")
        self.assertTrue(ok, answer)
        self.assertEqual(answer, {"message": "ok", "message_id": "A", "message_ids": ["B", "C", "D"]})
        self.assertTrue(self.url.endswith("/api/album"))
        self.assertEqual(self.contents, [PNG, b"jpg", PNG])
        self.assertEqual(self.payload["caption"], "hi")
        self.assertEqual(self.spooled(), [])

    def test_one_bad_image_sends_nothing(self):
        for bad in ({}, {"media_base64": "not base64!!"}, {"media_path": "/etc/hostname"},
                    {"media_path": os.path.join(self.media, "gone.jpg")}):
            ok, answer = whatsapp.send_album("123", [{"media_base64": B64}, bad])
            self.assertFalse(ok)
            self.assertIn("Image 2", answer["message"])
            self.assertEqual(self.spooled(), [])
        for count in (1, 31):
            self.assertFalse(whatsapp.send_album("123", [{"media_path": self.photo}] * count)[0])
        self.post.assert_not_called()

    def test_a_partly_sent_album_reports_what_went_out(self):
        self.answer = Mock(status_code=500, json=lambda: {
            "success": False, "message": "1 of 2 images were sent", "message_id": "A", "message_ids": ["B"]})
        ok, answer = whatsapp.send_album("123", [{"media_path": self.photo}] * 2)
        self.assertFalse(ok)
        self.assertEqual(answer, {"message": "1 of 2 images were sent", "message_id": "A", "message_ids": ["B"]})
