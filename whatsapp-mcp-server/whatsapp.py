import base64
import binascii
import contextlib
import mimetypes
import shutil
import stat
import sqlite3
import sys
import tempfile
from datetime import datetime
from dataclasses import dataclass
from typing import Optional, List, Tuple
import os.path
import time
import requests
import json
import audio

MESSAGES_DB_PATH = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', 'whatsapp-bridge', 'store', 'messages.db')
WHATSAPP_DB_PATH = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', 'whatsapp-bridge', 'store', 'whatsapp.db')
WHATSAPP_API_BASE_URL = "http://127.0.0.1:8080/api"

# Shared secret the bridge requires on every request (WHATSAPP_BRIDGE_TOKEN must match on both sides)
BRIDGE_TOKEN = os.environ.get("WHATSAPP_BRIDGE_TOKEN", "")
# The only directory files may be sent from; sending media is refused when unset
MEDIA_DIR = os.environ.get("WHATSAPP_MEDIA_DIR", "")


def _post(url: str, payload: dict) -> requests.Response:
    """POST to the local bridge with its shared secret and a timeout."""
    if not BRIDGE_TOKEN:
        raise requests.RequestException("WHATSAPP_BRIDGE_TOKEN is not set")
    return requests.post(url, json=payload, headers={"X-Bridge-Token": BRIDGE_TOKEN}, timeout=BRIDGE_TIMEOUT)


# Where media_base64 content is written for the send (the bridge allows it beside MEDIA_DIR).
# Needs no WHATSAPP_MEDIA_DIR; the bridge must use the same folder (WHATSAPP_SPOOL_DIR).
SPOOL_DIR = os.environ.get("WHATSAPP_SPOOL_DIR") or os.path.join(tempfile.gettempdir(), "whatsapp-mcp-spool")


def _inside(root: str, path: str) -> bool:
    if not root or not os.path.isabs(path):
        return False
    root = os.path.realpath(root)
    real = os.path.realpath(path)
    return os.path.commonpath([root, real]) == root


def _inside_media_dir(path: str) -> bool:
    """True only for an absolute path that resolves inside MEDIA_DIR or the spool folder (symlinks resolved)."""
    return _inside(MEDIA_DIR, path) or _inside(SPOOL_DIR, path)


def _spool_root() -> str:
    """The private folder under which each base64 file gets a folder of its own."""
    os.makedirs(SPOOL_DIR, mode=0o700, exist_ok=True)
    st = os.lstat(SPOOL_DIR)
    if not stat.S_ISDIR(st.st_mode) or (hasattr(os, "getuid") and st.st_uid != os.getuid()):
        raise MediaInputError("the spool folder for media_base64 is not a folder of this user")
    os.chmod(SPOOL_DIR, 0o700)
    return SPOOL_DIR

# Largest file accepted as base64 content (decoded bytes). The bridge reads the whole
# file into memory and WhatsApp itself caps documents at about 100 MB.
MAX_MEDIA_BYTES = int(os.environ.get("WHATSAPP_MAX_MEDIA_BYTES", str(64 * 1024 * 1024)))


# The bridge refuses an album outside these bounds too (album.go).
ALBUM_MIN_IMAGES = 2
ALBUM_MAX_IMAGES = 30


class MediaInputError(ValueError):
    """The media arguments are unusable; the message is shown to the caller."""


# First bytes of common file types, for media_base64 sent without a name or type
# (a PCP handle carries neither): the extension decides how the bridge sends it.
_MAGIC = (
    (b"\xff\xd8\xff", ".jpg"),
    (b"\x89PNG\r\n\x1a\n", ".png"),
    (b"GIF87a", ".gif"),
    (b"GIF89a", ".gif"),
    (b"%PDF-", ".pdf"),
    (b"OggS", ".ogg"),
    (b"ID3", ".mp3"),
    (b"\x1aE\xdf\xa3", ".webm"),
    (b"PK\x03\x04", ".zip"),
)


def _sniff_extension(data: bytes) -> str:
    """The extension the content's first bytes say, or "" when they say nothing known."""
    for magic, ext in _MAGIC:
        if data.startswith(magic):
            return ext
    if data[:4] == b"RIFF" and data[8:12] == b"WEBP":
        return ".webp"
    if data[:4] == b"RIFF" and data[8:12] == b"WAVE":
        return ".wav"
    if data[4:8] == b"ftyp":
        brand = data[8:12]
        if brand in (b"M4A ", b"M4B "):
            return ".m4a"
        if brand in (b"heic", b"heix", b"mif1"):
            return ".heic"
        if brand.startswith(b"qt"):
            return ".mov"
        return ".mp4"
    return ""


def _media_filename(filename: str, mime_type: str, data: bytes = b"") -> str:
    """A plain, safe file name; the extension decides how the bridge sends it. Without a
    name or a known mime_type, the content's first bytes give the extension."""
    name = os.path.basename((filename or "").replace("\\", "/")).strip()
    name = "".join(c for c in name if c.isprintable() and c not in '<>:"|?*\x00')
    if name in ("", ".", ".."):
        name = ""
    ext = os.path.splitext(name)[1]
    if not ext and mime_type:
        guessed = mimetypes.guess_extension(mime_type.split(";")[0].strip().lower()) or ""
        name = (name or "file") + guessed
        ext = guessed
    if not ext and data:
        sniffed = _sniff_extension(data)
        name = (name or "file") + sniffed
        ext = sniffed
    if not name or not ext:
        raise MediaInputError(
            "filename with an extension (or a known mime_type) is required with media_base64 "
            "when the file's type cannot be told from its content"
        )
    return name[-120:]


@contextlib.contextmanager
def _media_source(media_path: str, media_base64: str, filename: str, mime_type: str):
    """Yield the path of the file to send: media_path as given, or media_base64 written to a
    private temp folder (SPOOL_DIR) that is removed afterwards, with no need for MEDIA_DIR.
    Exactly one of the two."""
    if bool(media_path) == bool(media_base64):
        raise MediaInputError("Give exactly one of media_path and media_base64")
    if media_path:
        yield media_path
        return
    text = media_base64.strip()
    if text.startswith("data:"):
        text = text.partition(",")[2]
    if len(text) * 3 // 4 > MAX_MEDIA_BYTES + 3:
        raise MediaInputError(f"media_base64 is larger than the {MAX_MEDIA_BYTES // (1024 * 1024)} MiB limit")
    try:
        data = base64.b64decode("".join(text.split()), validate=True)
    except (binascii.Error, ValueError):
        raise MediaInputError(
            "media_base64 is not valid base64 (a PCP handle to a text file gives its text: "
            'pass it as {"$result": "<id>", "as": "base64"})'
        )
    if not data:
        raise MediaInputError("media_base64 is empty")
    if len(data) > MAX_MEDIA_BYTES:
        raise MediaInputError(f"media_base64 is larger than the {MAX_MEDIA_BYTES // (1024 * 1024)} MiB limit")
    name = _media_filename(filename, mime_type, data)
    folder = tempfile.mkdtemp(prefix=".pcp-", dir=_spool_root())  # mode 0700, random name
    try:
        path = os.path.join(folder, name)
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "wb") as f:
            f.write(data)
        yield path
    finally:
        shutil.rmtree(folder, ignore_errors=True)


# (connect, read) timeout for calls to the bridge. The read timeout is generous
# because the bridge uploads media to WhatsApp before it responds.
BRIDGE_TIMEOUT = (5, 300)

def _check_non_negative(**values: int) -> None:
    # SQLite treats a negative LIMIT as "no limit", so a stray -1 would dump the
    # whole table instead of failing.
    for name, value in values.items():
        if value < 0:
            raise ValueError(f"'{name}' must be 0 or greater, got {value}")

def _load_contacts():
    """Read saved contact names and the LID <-> phone map from the bridge's whatsmeow store.

    messages.db only has names for groups and a few contacts, so LID chats show up as bare numbers.
    Returns (names set here, saved names, push/business names, lid -> phone), the names keyed by JID user part.
    """
    saved, fallback, lid_to_pn = {}, {}, {}
    overrides = {}
    # Names set with set_contact_name live in the bridge's messages.db. An older bridge has no table.
    try:
        conn = sqlite3.connect(f"file:{MESSAGES_DB_PATH}?mode=ro", uri=True)
        try:
            for jid, name in conn.execute("SELECT jid, name FROM contact_names"):
                overrides[jid.split('@')[0]] = name
        finally:
            conn.close()
    except sqlite3.Error:
        pass
    try:
        conn = sqlite3.connect(f"file:{WHATSAPP_DB_PATH}?mode=ro", uri=True)
        try:
            for jid, first, full, push, business in conn.execute(
                "SELECT their_jid, first_name, full_name, push_name, business_name FROM whatsmeow_contacts"
            ):
                user = jid.split('@')[0]
                if full or first:
                    saved.setdefault(user, full or first)
                elif push or business:
                    fallback.setdefault(user, push or business)
            lid_to_pn = dict(conn.execute("SELECT lid, pn FROM whatsmeow_lid_map"))
        finally:
            conn.close()
    except sqlite3.Error as e:
        print(f"Database error while loading contact names: {e}", file=sys.stderr)
    return overrides, saved, fallback, lid_to_pn

RESOLVER_TTL_SECONDS = 10
_resolver_cache = (0.0, None)

def _make_resolvers():
    """Build the name resolvers, reusing them for a few seconds so one request loads the contacts once."""
    global _resolver_cache
    loaded_at, resolvers = _resolver_cache
    if resolvers is None or time.monotonic() - loaded_at > RESOLVER_TTL_SECONDS:
        resolvers = _build_resolvers()
        _resolver_cache = (time.monotonic(), resolvers)
    return resolvers

def _build_resolvers():
    overrides, saved, fallback, lid_to_pn = _load_contacts()
    pn_to_lid = {pn: lid for lid, pn in lid_to_pn.items()}

    def lookup(names, user):
        return names.get(user) or names.get(lid_to_pn.get(user, '')) or names.get(pn_to_lid.get(user, ''))

    def display_name(jid, stored):
        """Name set with set_contact_name, else saved contact name, else the stored chat name, else the contact's push name."""
        if not jid or jid.endswith('@g.us'):
            return stored
        user = jid.split('@')[0]
        useful_stored = None if stored == user else stored
        return lookup(overrides, user) or lookup(saved, user) or useful_stored or lookup(fallback, user) or stored

    def jid_matches(jid, phone):
        """True if the chat JID contains this phone number, directly or through the LID map."""
        user = jid.split('@')[0]
        return any(phone in ident for ident in (jid, lid_to_pn.get(user), pn_to_lid.get(user)) if ident)

    def phone_number(jid):
        """The phone number for a chat JID: mapped from the LID when there is one, else the JID's own number."""
        user = jid.split('@')[0]
        return lid_to_pn.get(user, user)

    return display_name, jid_matches, phone_number

def equivalent_jids(jid):
    """A chat's JID and its other address (phone number or LID, by the LID map), the JID itself first.

    The bridge stores a direct chat under its LID; a caller that has the phone-number JID still finds it.
    """
    user, _, server = jid.partition('@')
    try:
        _, _, _, lid_to_pn = _load_contacts()
    except Exception:
        return [jid]
    if server == 's.whatsapp.net':
        others = [f"{lid}@lid" for lid, pn in lid_to_pn.items() if pn == user]
    elif server == 'lid' and user in lid_to_pn:
        others = [f"{lid_to_pn[user]}@s.whatsapp.net"]
    else:
        others = []
    return [jid] + others


def _in_clause(values):
    return "(" + ", ".join("?" for _ in values) + ")"


def _connect():
    """Open messages.db with display_name() and jid_matches() available in SQL."""
    display_name, jid_matches, _ = _make_resolvers()
    conn = sqlite3.connect(MESSAGES_DB_PATH)
    conn.create_function("display_name", 2, display_name)
    conn.create_function("jid_matches", 2, jid_matches)
    return conn

@dataclass
class Message:
    timestamp: datetime
    sender: str
    content: str
    is_from_me: bool
    chat_jid: str
    id: str
    chat_name: Optional[str] = None
    media_type: Optional[str] = None
    quoted_message_id: Optional[str] = None  # set when this message is a reply
    placeholder: bool = False  # the bridge stored a stand-in: it could not read the message

    def __post_init__(self):
        # SQLite returns 0/1; the declared type (and the MCP output) is a bool.
        self.is_from_me = bool(self.is_from_me)

@dataclass
class Chat:
    jid: str
    name: Optional[str]
    last_message_time: Optional[datetime]
    last_message: Optional[str] = None
    last_sender: Optional[str] = None
    last_is_from_me: Optional[bool] = None

    def __post_init__(self):
        if self.last_is_from_me is not None:
            self.last_is_from_me = bool(self.last_is_from_me)

    @property
    def is_group(self) -> bool:
        """Determine if chat is a group based on JID pattern."""
        return self.jid.endswith("@g.us")

@dataclass
class Contact:
    phone_number: str
    name: Optional[str]
    jid: str

@dataclass
class MessageContext:
    message: Message
    before: List[Message]
    after: List[Message]

def get_sender_name(sender_jid: str) -> str:
    try:
        conn = _connect()
        cursor = conn.cursor()
        
        # First try matching by exact JID
        cursor.execute("""
            SELECT name
            FROM chats
            WHERE jid = ?
            LIMIT 1
        """, (sender_jid,))
        
        result = cursor.fetchone()
        
        # If no result, try looking for the number within JIDs
        if not result:
            # Extract the phone number part if it's a JID
            if '@' in sender_jid:
                phone_part = sender_jid.split('@')[0]
            else:
                phone_part = sender_jid
                
            cursor.execute("""
                SELECT name
                FROM chats
                WHERE jid LIKE ?
                LIMIT 1
            """, (f"%{phone_part}%",))
            
            result = cursor.fetchone()
        
        if result and result[0]:
            stored = result[0]
        else:
            stored = None
        display_name, _, _ = _make_resolvers()
        return display_name(sender_jid, stored) or sender_jid
        
    except sqlite3.Error as e:
        print(f"Database error while getting sender name: {e}", file=sys.stderr)
        return sender_jid
    finally:
        if 'conn' in locals():
            conn.close()

def _quoted_column(cursor, table: str = "messages") -> str:
    """SQL for the quoted message ID, or NULL when the bridge has not added the
    quoted_message_id column to messages.db yet (it does so on start)."""
    cursor.execute("SELECT 1 FROM pragma_table_info('messages') WHERE name = 'quoted_message_id'")
    return f"{table}.quoted_message_id" if cursor.fetchone() else "NULL"


def _mark_placeholders(cursor, messages) -> None:
    """Set .placeholder on the messages the bridge stored as stand-ins (messages.placeholder = 1)."""
    cursor.execute("SELECT 1 FROM pragma_table_info('messages') WHERE name = 'placeholder'")
    if not cursor.fetchone():
        return
    for message in messages:
        cursor.execute("SELECT placeholder FROM messages WHERE id = ? AND chat_jid = ?", (message.id, message.chat_jid))
        row = cursor.fetchone()
        message.placeholder = bool(row and row[0])


PLACEHOLDER_MARK = "(placeholder: the bridge could not read this message, so what the person wrote is unknown)"


def format_message(message: Message, show_chat_info: bool = True) -> str:
    """Print a single message with consistent formatting."""
    output = ""
    
    if show_chat_info and message.chat_name:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] Chat: {message.chat_name} "
    else:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] "
        
    # The ID is shown for every message, so it can be used with
    # reply_to_message_id, react_to_message and get_message_context.
    if message.media_type:
        content_prefix = f"[{message.media_type} - Message ID: {message.id} - Chat JID: {message.chat_jid}] "
    else:
        content_prefix = f"[Message ID: {message.id}] "
    reply = f" (reply to {message.quoted_message_id})" if message.quoted_message_id else ""

    try:
        sender_name = get_sender_name(message.sender) if not message.is_from_me else "Me"
        content = f"{PLACEHOLDER_MARK} {message.content}" if message.placeholder else message.content
        output += f"From: {sender_name}{reply}: {content_prefix}{content}\n"
    except Exception as e:
        print(f"Error formatting message: {e}", file=sys.stderr)
    return output

def format_messages_list(messages: List[Message], show_chat_info: bool = True) -> str:
    output = ""
    if not messages:
        output += "No messages to display."
        return output
    
    for message in messages:
        output += format_message(message, show_chat_info)
    return output

def _fts_ready(cursor) -> bool:
    """True when the FTS5 index exists and is kept up to date.

    The bridge creates messages_fts and its triggers only when built with
    -tags sqlite_fts5, and drops the triggers when run without it; then the
    index is stale, so it must not be used. Python's sqlite3 also needs FTS5.
    """
    cursor.execute("SELECT 1 FROM sqlite_master WHERE type='trigger' AND name='messages_ai'")
    if cursor.fetchone() is None:
        return False
    try:
        cursor.execute("SELECT 1 FROM messages_fts LIMIT 0")
    except sqlite3.OperationalError:
        return False
    return True


HISTORY_CAVEAT = (
    "Note: this history may be incomplete. Messages from before the bridge stored them, or sent "
    "while the bridge was offline, can be missing; request_chat_history asks the owner's phone "
    "for a chat's missing messages. Do not state that a message was never sent or that nothing "
    "was said; say it is not in the stored history."
)


def history_note(cursor, chat_jids, filtered: bool = False) -> str:
    """A note for list_messages' answer: what each chat's stored history covers, and that it may have gaps.

    The first stored message being one from the other side is a sign the owner's own opening
    message is missing, so that is said too.
    """
    lines = [HISTORY_CAVEAT]
    if filtered:
        lines.append("The ranges below cover each chat's whole stored history, not only the messages matching this search or date range.")
    for jid in chat_jids:
        cursor.execute(
            "SELECT MIN(timestamp), MAX(timestamp), COUNT(*) FROM messages WHERE chat_jid = ?", (jid,))
        first, last, count = cursor.fetchone()
        if not count:
            continue
        cursor.execute(
            "SELECT is_from_me FROM messages WHERE chat_jid = ? ORDER BY timestamp ASC LIMIT 1", (jid,))
        first_from_me = cursor.fetchone()[0]
        line = f"Stored history of {jid}: {count} messages from {first} to {last}."
        if not first_from_me and not jid.endswith("@g.us"):
            line += " Its earliest stored message is from the other side, so what was said before it may be missing."
        lines.append(line)
    return "\n".join(lines)



def list_messages(
    after: Optional[str] = None,
    before: Optional[str] = None,
    sender_phone_number: Optional[str] = None,
    chat_jid: Optional[str] = None,
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1
) -> str:
    """Get messages matching the specified criteria with optional context."""
    _check_non_negative(limit=limit, page=page, context_before=context_before, context_after=context_after)
    try:
        conn = _connect()
        cursor = conn.cursor()
        
        # Build base query
        query_parts = [f"SELECT messages.timestamp, messages.sender, display_name(chats.jid, chats.name), messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type, {_quoted_column(cursor)} FROM messages"]
        query_parts.append("JOIN chats ON messages.chat_jid = chats.jid")
        where_clauses = []
        params = []
        
        # Add filters
        if after:
            try:
                after = datetime.fromisoformat(after)
            except ValueError:
                raise ValueError(f"Invalid date format for 'after': {after}. Please use ISO-8601 format.")
            
            where_clauses.append("messages.timestamp > ?")
            params.append(after)

        if before:
            try:
                before = datetime.fromisoformat(before)
            except ValueError:
                raise ValueError(f"Invalid date format for 'before': {before}. Please use ISO-8601 format.")
            
            where_clauses.append("messages.timestamp < ?")
            params.append(before)

        if sender_phone_number:
            where_clauses.append("messages.sender = ?")
            params.append(sender_phone_number)
            
        if chat_jid:
            jids = equivalent_jids(chat_jid)
            where_clauses.append(f"messages.chat_jid IN {_in_clause(jids)}")
            params.extend(jids)
            
        if query:
            # #280: prefer FTS5 (inverted index) over LIKE %q% (full scan).
            if _fts_ready(cursor):
                query_parts.append("JOIN messages_fts ON messages_fts.rowid = messages.rowid")
                where_clauses.append("messages_fts MATCH ?")
                # Quote the query so FTS5 treats it as a literal phrase, not
                # its query syntax (AND / NEAR / column filters); escape ".
                # The trailing * makes the last word a prefix, so "meet" still
                # finds "meeting" as it did with LIKE.
                params.append('"' + query.replace('"', '""') + '"*')
            else:
                where_clauses.append("LOWER(messages.content) LIKE LOWER(?)")
                params.append(f"%{query}%")

        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))
            
        # Add pagination
        offset = page * limit
        query_parts.append("ORDER BY messages.timestamp DESC")
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])
        
        cursor.execute(" ".join(query_parts), tuple(params))
        messages = cursor.fetchall()
        
        result = []
        for msg in messages:
            message = Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7],
                quoted_message_id=msg[8],
            )
            result.append(message)
            
        _mark_placeholders(cursor, result)
        if include_context and result:
            # Add context for each message
            messages_with_context = []
            for msg in result:
                context = get_message_context(msg.id, context_before, context_after)
                messages_with_context.extend(context.before)
                messages_with_context.append(context.message)
                messages_with_context.extend(context.after)
            
            output = format_messages_list(messages_with_context, show_chat_info=True)
            shown = messages_with_context
        else:
            # Format and display messages without context
            output = format_messages_list(result, show_chat_info=True)
            shown = result
        chat_jids = equivalent_jids(chat_jid) if chat_jid else list(dict.fromkeys(m.chat_jid for m in shown))
        filtered = bool(after or before or query or sender_phone_number)
        return output + "\n\n" + history_note(cursor, chat_jids[:5], filtered)
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return f"Database error: {e}"
    finally:
        if 'conn' in locals():
            conn.close()


def get_message_context(
    message_id: str,
    before: int = 5,
    after: int = 5
) -> MessageContext:
    """Get context around a specific message."""
    _check_non_negative(before=before, after=after)
    try:
        conn = _connect()
        cursor = conn.cursor()
        
        quoted = _quoted_column(cursor)

        # Get the target message first
        cursor.execute(f"""
            SELECT messages.timestamp, messages.sender, display_name(chats.jid, chats.name), messages.content, messages.is_from_me, chats.jid, messages.id, messages.chat_jid, messages.media_type, {quoted}
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.id = ?
        """, (message_id,))
        msg_data = cursor.fetchone()
        
        if not msg_data:
            raise ValueError(f"Message with ID {message_id} not found")
            
        target_message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[8],
            quoted_message_id=msg_data[9],
        )
        
        # Get messages before
        cursor.execute(f"""
            SELECT messages.timestamp, messages.sender, display_name(chats.jid, chats.name), messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type, {quoted}
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp < ?
            ORDER BY messages.timestamp DESC
            LIMIT ?
        """, (msg_data[7], msg_data[0], before))
        
        before_messages = []
        for msg in cursor.fetchall():
            before_messages.append(Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7],
                quoted_message_id=msg[8],
            ))
        
        # Get messages after
        cursor.execute(f"""
            SELECT messages.timestamp, messages.sender, display_name(chats.jid, chats.name), messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type, {quoted}
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp > ?
            ORDER BY messages.timestamp ASC
            LIMIT ?
        """, (msg_data[7], msg_data[0], after))
        
        after_messages = []
        for msg in cursor.fetchall():
            after_messages.append(Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7],
                quoted_message_id=msg[8],
            ))
        
        _mark_placeholders(cursor, [target_message, *before_messages, *after_messages])
        return MessageContext(
            message=target_message,
            before=before_messages,
            after=after_messages
        )
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        raise
    finally:
        if 'conn' in locals():
            conn.close()


def list_chats(
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active"
) -> List[Chat]:
    """Get chats matching the specified criteria."""
    _check_non_negative(limit=limit, page=page)
    try:
        conn = _connect()
        cursor = conn.cursor()
        
        # Build base query
        query_parts = ["""
            SELECT 
                chats.jid,
                display_name(chats.jid, chats.name),
                chats.last_message_time,
                {last_cols}
            FROM chats
        """.format(last_cols=(
            "messages.content as last_message, messages.sender as last_sender, messages.is_from_me as last_is_from_me"
            if include_last_message
            # Without the JOIN the messages table is not in FROM, so selecting
            # its columns fails; the error is caught and an empty list returned.
            else "NULL as last_message, NULL as last_sender, NULL as last_is_from_me"
        ))]
        
        if include_last_message:
            # #282: join to the actual latest message via rowid subquery,
            # not by chats.last_message_time = messages.timestamp. The
            # timestamp-equality join drops chats where the two columns
            # drift, and duplicates chat rows when two messages in the
            # same chat share a timestamp.
            query_parts.append("""
                LEFT JOIN messages ON messages.rowid = (
                    SELECT rowid FROM messages
                    WHERE chat_jid = chats.jid
                    ORDER BY timestamp DESC
                    LIMIT 1
                )
            """)
            
        where_clauses = []
        params = []
        
        if query:
            where_clauses.append("(LOWER(display_name(chats.jid, chats.name)) LIKE LOWER(?) OR chats.jid LIKE ?)")
            params.extend([f"%{query}%", f"%{query}%"])
            
        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))
            
        # Add sorting
        order_by = "chats.last_message_time DESC" if sort_by == "last_active" else "display_name(chats.jid, chats.name)"
        query_parts.append(f"ORDER BY {order_by}")
        
        # Add pagination
        offset = (page ) * limit
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])
        
        cursor.execute(" ".join(query_parts), tuple(params))
        chats = cursor.fetchall()
        
        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_is_from_me=chat_data[5]
            )
            result.append(chat)
            
        return result
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def search_contacts(query: str) -> List[Contact]:
    """Search contacts by name or phone number."""
    try:
        conn = _connect()
        cursor = conn.cursor()
        
        # Split query into characters to support partial matching
        search_pattern = '%' +query + '%'
        
        cursor.execute("""
            SELECT DISTINCT 
                jid,
                display_name(jid, name) AS resolved_name
            FROM chats
            WHERE 
                (LOWER(display_name(jid, name)) LIKE LOWER(?) OR LOWER(jid) LIKE LOWER(?) OR jid_matches(jid, ?))
                AND jid NOT LIKE '%@g.us'
            ORDER BY resolved_name, jid
            LIMIT 50
        """, (search_pattern, search_pattern, query))
        
        contacts = cursor.fetchall()
        _, _, phone_number = _make_resolvers()
        
        result = []
        for contact_data in contacts:
            contact = Contact(
                phone_number=phone_number(contact_data[0]),
                name=contact_data[1],
                jid=contact_data[0]
            )
            result.append(contact)
            
        return result
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> List[Chat]:
    """Get all chats involving the contact.
    
    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    _check_non_negative(limit=limit, page=page)
    try:
        conn = _connect()
        cursor = conn.cursor()
        
        # Find the matching chats first and only then attach the last message.
        # Joining on every message (and relying on DISTINCT) returned one row
        # per message the contact had sent, not one per chat.
        jids = equivalent_jids(jid)
        cursor.execute("""
            SELECT
                c.jid,
                display_name(c.jid, c.name),
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON m.rowid = (
                SELECT rowid FROM messages
                WHERE chat_jid = c.jid
                ORDER BY timestamp DESC
                LIMIT 1
            )
            WHERE c.jid IN {jids_in}
                OR c.jid IN (SELECT chat_jid FROM messages WHERE sender = ?)
            ORDER BY c.last_message_time DESC
            LIMIT ? OFFSET ?
        """.replace("{jids_in}", _in_clause(jids)), (*jids, jid, limit, page * limit))
        
        chats = cursor.fetchall()
        
        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_is_from_me=chat_data[5]
            )
            result.append(chat)
            
        return result
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def get_last_interaction(jid: str) -> Optional[str]:
    """Get most recent message involving the contact."""
    try:
        conn = _connect()
        cursor = conn.cursor()
        
        cursor.execute(f"""
            SELECT 
                m.timestamp,
                m.sender,
                display_name(c.jid, c.name),
                m.content,
                m.is_from_me,
                c.jid,
                m.id,
                m.media_type,
                {_quoted_column(cursor, "m")}
            FROM messages m
            JOIN chats c ON m.chat_jid = c.jid
            WHERE m.sender = ? OR c.jid IN {_in_clause(equivalent_jids(jid))}
            ORDER BY m.timestamp DESC
            LIMIT 1
        """, (jid, *equivalent_jids(jid)))
        
        msg_data = cursor.fetchone()
        
        if not msg_data:
            return None
            
        message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[7],
            quoted_message_id=msg_data[8],
        )
        
        return format_message(message)
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return None
    finally:
        if 'conn' in locals():
            conn.close()


def get_chat(chat_jid: str, include_last_message: bool = True) -> Optional[Chat]:
    """Get chat metadata by JID."""
    try:
        conn = _connect()
        cursor = conn.cursor()
        
        query = """
            SELECT 
                c.jid,
                display_name(c.jid, c.name),
                c.last_message_time,
                {last_cols}
            FROM chats c
        """.format(last_cols=(
            "m.content as last_message, m.sender as last_sender, m.is_from_me as last_is_from_me"
            if include_last_message
            else "NULL as last_message, NULL as last_sender, NULL as last_is_from_me"
        ))
        
        if include_last_message:
            # #282: rowid subquery instead of timestamp equality join.
            query += """
                LEFT JOIN messages m ON m.rowid = (
                    SELECT rowid FROM messages
                    WHERE chat_jid = c.jid
                    ORDER BY timestamp DESC
                    LIMIT 1
                )
            """
            
        jids = equivalent_jids(chat_jid)
        query += f" WHERE c.jid IN {_in_clause(jids)} ORDER BY c.last_message_time DESC"
        
        cursor.execute(query, tuple(jids))
        chat_data = cursor.fetchone()
        
        if not chat_data:
            return None
            
        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_is_from_me=chat_data[5]
        )
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return None
    finally:
        if 'conn' in locals():
            conn.close()


def get_direct_chat_by_contact(sender_phone_number: str) -> Optional[Chat]:
    """Get chat metadata by sender phone number."""
    try:
        conn = _connect()
        cursor = conn.cursor()
        
        # #282: rowid subquery instead of timestamp equality join.
        cursor.execute("""
            SELECT
                c.jid,
                display_name(c.jid, c.name),
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON m.rowid = (
                SELECT rowid FROM messages
                WHERE chat_jid = c.jid
                ORDER BY timestamp DESC
                LIMIT 1
            )
            WHERE jid_matches(c.jid, ?) AND c.jid NOT LIKE '%@g.us'
            LIMIT 1
        """, (sender_phone_number,))
        
        chat_data = cursor.fetchone()
        
        if not chat_data:
            return None
            
        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_is_from_me=chat_data[5]
        )
        
    except sqlite3.Error as e:
        print(f"Database error: {e}", file=sys.stderr)
        return None
    finally:
        if 'conn' in locals():
            conn.close()

def send_message(*args, **kwargs) -> Tuple[bool, str]:
    ok, message, _ = send_message_full(*args, **kwargs)
    return ok, message


def send_message_full(
    recipient: str,
    message: str,
    reply_to_message_id: Optional[str] = None,
    reply_to_sender_jid: Optional[str] = None,
    mentions: Optional[List[str]] = None,
) -> Tuple[bool, str, str]:
    """Send a text message; returns (success, message, sent message id or "")."""
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided", ""

        payload = {
            "recipient": recipient,
            "message": message,
        }
        # #121: quote-reply to an existing message. sender_jid is required for
        # group replies (WhatsApp needs to know whose message you're quoting);
        # for direct chats the field is optional.
        if reply_to_message_id:
            payload["reply_to_message_id"] = reply_to_message_id
        if reply_to_sender_jid:
            payload["reply_to_sender_jid"] = reply_to_sender_jid
        if mentions:
            payload["mentions"] = list(mentions)

        return _send_to_bridge(payload)

    except requests.Timeout:
        return False, "Timed out waiting for the WhatsApp bridge. The message may still have been sent, so check the chat before retrying.", ""
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}", ""
    except Exception as e:
        return False, f"Unexpected error: {str(e)}", ""

def send_file(recipient: str, media_path: str = "", caption: str = "", media_base64: str = "",
              filename: str = "", mime_type: str = "") -> Tuple[bool, str]:
    ok, message, _ = send_file_full(recipient, media_path, caption, media_base64, filename, mime_type)
    return ok, message


def send_file_full(recipient: str, media_path: str = "", caption: str = "", media_base64: str = "",
                   filename: str = "", mime_type: str = "") -> Tuple[bool, str, str]:
    """Send a file; returns (success, message, sent message id or "")."""
    try:
        if not recipient:
            return False, "Recipient must be provided", ""
        with _media_source(media_path, media_base64, filename, mime_type) as path:
            if not _inside_media_dir(path):
                return False, "Media path must be an absolute path inside WHATSAPP_MEDIA_DIR", ""
            if not os.path.isfile(path):
                return False, f"Media file not found: {path}", ""
            payload = {
                "recipient": recipient,
                "media_path": path,
                # The bridge uses "message" as the caption for images, videos and documents.
                "message": caption,
            }
            return _send_to_bridge(payload)
    except MediaInputError as e:
        return False, str(e), ""
    except requests.Timeout:
        return False, "Timed out waiting for the WhatsApp bridge. The message may still have been sent, so check the chat before retrying.", ""
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}", ""
    except Exception as e:
        return False, f"Unexpected error: {str(e)}", ""


def send_album(recipient: str, files: List[dict], caption: str = "") -> Tuple[bool, dict]:
    """Send several images as one album. Each file is a dict with media_path or media_base64
    (and optional filename, mime_type). Returns (success, answer): the answer has message and,
    for what was sent, message_id (the album's header) and message_ids (its images)."""
    try:
        if not recipient:
            return False, {"message": "Recipient must be provided"}
        if not ALBUM_MIN_IMAGES <= len(files) <= ALBUM_MAX_IMAGES:
            return False, {"message": f"An album takes {ALBUM_MIN_IMAGES} to {ALBUM_MAX_IMAGES} images, got {len(files)}"}
        with contextlib.ExitStack() as spooled:
            paths = []
            for i, f in enumerate(files, 1):
                try:
                    path = spooled.enter_context(_media_source(
                        f.get("media_path") or "", f.get("media_base64") or "",
                        f.get("filename") or "", f.get("mime_type") or ""))
                except MediaInputError as e:
                    return False, {"message": f"Image {i}: {e}"}
                if not _inside_media_dir(path):
                    return False, {"message": f"Image {i}: media path must be an absolute path inside WHATSAPP_MEDIA_DIR"}
                if not os.path.isfile(path):
                    return False, {"message": f"Image {i}: media file not found: {path}"}
                paths.append(path)
            response = _post(f"{WHATSAPP_API_BASE_URL}/album",
                             {"recipient": recipient, "media_paths": paths, "caption": caption})
        try:
            body = response.json()
        except ValueError:
            return False, {"message": f"Error: HTTP {response.status_code} - {response.text}"}
        # A failure can come after some images went out: keep their ids.
        answer = {"message": body.get("message", f"HTTP {response.status_code}")}
        answer.update({k: body[k] for k in ("message_id", "message_ids") if body.get(k)})
        return response.status_code == 200 and body.get("success", False), answer
    except requests.Timeout:
        return False, {"message": "Timed out waiting for the WhatsApp bridge. The album may still be sent, so check the chat before retrying."}
    except requests.RequestException as e:
        return False, {"message": f"Request error: {str(e)}"}
    except Exception as e:
        return False, {"message": f"Unexpected error: {str(e)}"}


def _send_to_bridge(payload: dict) -> Tuple[bool, str, str]:
    response = _post(f"{WHATSAPP_API_BASE_URL}/send", payload)
    try:
        result = response.json()
    except ValueError:
        return False, f"Error: HTTP {response.status_code} - {response.text}", ""
    if response.status_code == 200:
        return result.get("success", False), result.get("message", "Unknown response"), result.get("message_id", "") or ""
    return False, f"Error: HTTP {response.status_code} - {response.text}", ""


def send_audio_message(recipient: str, media_path: str = "", media_base64: str = "",
                       filename: str = "", mime_type: str = "") -> Tuple[bool, str]:
    ok, message, _ = send_audio_message_full(recipient, media_path, media_base64, filename, mime_type)
    return ok, message


def send_audio_message_full(recipient: str, media_path: str = "", media_base64: str = "",
                            filename: str = "", mime_type: str = "") -> Tuple[bool, str, str]:
    """Send audio as a voice message; returns (success, message, sent message id or "")."""
    converted_path = None
    try:
        if not recipient:
            return False, "Recipient must be provided", ""
        with _media_source(media_path, media_base64, filename, mime_type) as path:
            if not _inside_media_dir(path):
                return False, "Media path must be an absolute path inside WHATSAPP_MEDIA_DIR", ""
            if not os.path.isfile(path):
                return False, f"Media file not found: {path}", ""
            if not path.endswith(".ogg"):
                try:
                    converted_path = audio.convert_to_opus_ogg_temp(path, directory=os.path.dirname(path))
                    path = converted_path
                except Exception as e:
                    return False, f"Error converting file to opus ogg. You likely need to install ffmpeg: {str(e)}", ""
            return _send_to_bridge({"recipient": recipient, "media_path": path})
    except MediaInputError as e:
        return False, str(e), ""
    except requests.Timeout:
        return False, "Timed out waiting for the WhatsApp bridge. The message may still have been sent, so check the chat before retrying.", ""
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}", ""
    except Exception as e:
        return False, f"Unexpected error: {str(e)}", ""
    finally:
        if converted_path is not None:
            try:
                os.unlink(converted_path)
            except OSError:
                # Cleanup must not replace the bridge's send result.
                pass


def _bridge_call(path: str, payload: dict, what: str) -> Tuple[bool, dict]:
    """POST to a bridge contacts endpoint. Returns (success, the bridge's answer, or {"message": why})."""
    try:
        response = _post(f"{WHATSAPP_API_BASE_URL}/{path}", payload)
        try:
            body = response.json()
        except ValueError:
            return False, {"message": f"Error: HTTP {response.status_code} - {response.text}"}
        if response.status_code != 200 or not body.get("success", False):
            return False, {"message": body.get("message", f"Error: HTTP {response.status_code}")}
        return True, body
    except requests.Timeout:
        return False, {"message": f"Timed out waiting for the WhatsApp bridge while {what}."}
    except requests.RequestException as e:
        return False, {"message": f"Request error: {str(e)}"}


def list_contacts(query: str = "", limit: int = 50, page: int = 0) -> Tuple[bool, dict]:
    """List contacts the bridge knows, with every name it has for each (local, saved, push, business)."""
    if limit < 1 or limit > 200:
        return False, {"message": "'limit' must be between 1 and 200"}
    if page < 0:
        return False, {"message": "'page' must be 0 or greater"}
    return _bridge_call("contacts/list", {"query": query, "limit": limit, "offset": page * limit}, "listing contacts")


def check_numbers_on_whatsapp(phone_numbers: List[str]) -> Tuple[bool, dict]:
    """Ask WhatsApp which of up to 20 phone numbers are registered."""
    if not phone_numbers:
        return False, {"message": "At least one phone number is required"}
    if len(phone_numbers) > 20:
        return False, {"message": "At most 20 phone numbers per check"}
    return _bridge_call("contacts/check", {"phones": phone_numbers}, "checking numbers")


def set_contact_name(contact: str, name: str) -> Tuple[bool, str]:
    """Give a contact a local name (empty name removes it). Returns (success, message)."""
    if not contact or not contact.strip():
        return False, "Contact must be a phone number or a JID"
    ok, body = _bridge_call("contacts/set", {"contact": contact, "name": name}, "saving the name")
    return ok, body.get("message", "Unknown response")


def request_chat_history(
    chat_jid: str, pages: int = 4, before_message_id: str = "", message_ids: Optional[List[str]] = None
) -> Tuple[bool, dict]:
    """Ask the owner's phone for a chat's history, to fill messages missing from the store.

    The bridge asks the phone by id for the chat's messages it knows of but has not stored
    (newer than the newest stored one included: ids its session store kept, ids stored replies
    quote, and message_ids), and for 50 messages before the chat's newest stored message (or
    before_message_id), page after page. The phone answers within a minute or so while it is
    online, and the bridge stores both sides of the chat as they come.

    Returns (success, the bridge's answer, or {"message": why}).
    """
    if not chat_jid or "@" not in chat_jid:
        return False, {"message": "chat_jid must be a chat JID, such as 123@lid or 31612345678@s.whatsapp.net"}
    _check_non_negative(pages=pages)
    payload = {"chat_jid": chat_jid, "pages": pages}
    if before_message_id:
        payload["before_message_id"] = before_message_id
    ids = [i.strip() for i in (message_ids or []) if i and i.strip()]
    if len(ids) > 50:
        return False, {"message": "At most 50 message_ids at a time"}
    if ids:
        payload["message_ids"] = ids
    try:
        response = _post(f"{WHATSAPP_API_BASE_URL}/backfill", payload)
        try:
            body = response.json()
        except ValueError:
            return False, {"message": f"Error: HTTP {response.status_code} - {response.text}"}
        if response.status_code != 200 or not body.get("success", False):
            return False, {"message": body.get("message", f"Error: HTTP {response.status_code}")}
        return True, body
    except requests.Timeout:
        return False, {"message": "Timed out waiting for the WhatsApp bridge while asking the phone for history."}
    except requests.RequestException as e:
        return False, {"message": f"Request error: {str(e)}"}


def _message_action(path: str, payload: dict, what: str) -> Tuple[bool, str]:
    """POST an edit or a revoke to the bridge; (success, the bridge's message)."""
    if not payload.get("message_id"):
        return False, "message_id must be provided"
    if not payload.get("chat_jid") or "@" not in payload["chat_jid"]:
        return False, "chat_jid must be the chat's JID, as list_messages gives it"
    try:
        response = _post(f"{WHATSAPP_API_BASE_URL}/{path}", payload)
        try:
            body = response.json()
        except ValueError:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
        return bool(body.get("success", False)) and response.status_code == 200, body.get("message", f"HTTP {response.status_code}")
    except requests.Timeout:
        return False, f"Timed out waiting for the WhatsApp bridge. The {what} may still have gone out, so check the chat before retrying."
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"


def edit_message(chat_jid: str, message_id: str, new_text: str) -> Tuple[bool, str]:
    """Edit one of your own text messages (WhatsApp allows it for a short while after sending)."""
    if not (new_text or "").strip():
        return False, "new_text must not be empty; to remove a message use revoke_message"
    return _message_action("edit", {"chat_jid": chat_jid, "message_id": message_id, "message": new_text}, "edit")


def revoke_message(chat_jid: str, message_id: str) -> Tuple[bool, str]:
    """Delete a message for everyone: your own, or someone else's in a group you are an admin of."""
    return _message_action("revoke", {"chat_jid": chat_jid, "message_id": message_id}, "deletion")


def react_to_message(message_id: str, chat_jid: str, emoji: str) -> Tuple[bool, str]:
    """React to a WhatsApp message with an emoji.

    Args:
        message_id: The ID of the message to react to
        chat_jid: The JID of the chat containing the message
        emoji: The emoji to react with (empty string to remove reaction)

    Returns:
        A tuple of (success: bool, message: str)
    """
    try:
        # Validate input
        if not message_id:
            return False, "Message ID must be provided"

        if not chat_jid:
            return False, "Chat JID must be provided"

        url = f"{WHATSAPP_API_BASE_URL}/react"
        payload = {
            "message_id": message_id,
            "chat_jid": chat_jid,
            "emoji": emoji
        }

        response = _post(url, payload)

        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"

    except requests.Timeout:
        return False, "Timed out waiting for the WhatsApp bridge. The reaction may still have been sent, so check the chat before retrying."
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"


def download_media(message_id: str, chat_jid: str) -> Optional[str]:
    """Download media from a message and return the local file path.
    
    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message
    
    Returns:
        The local file path if download was successful, None otherwise
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/download"
        payload = {
            "message_id": message_id,
            "chat_jid": chat_jid
        }
        
        response = _post(url, payload)
        
        if response.status_code == 200:
            result = response.json()
            if result.get("success", False):
                path = result.get("path")
                print(f"Media downloaded successfully: {path}", file=sys.stderr)
                return path
            else:
                print(f"Download failed: {result.get('message', 'Unknown error')}", file=sys.stderr)
                return None
        else:
            print(f"Error: HTTP {response.status_code} - {response.text}", file=sys.stderr)
            return None
            
    except requests.RequestException as e:
        print(f"Request error: {str(e)}", file=sys.stderr)
        return None
    except json.JSONDecodeError:
        print(f"Error parsing response: {response.text}", file=sys.stderr)
        return None
    except Exception as e:
        print(f"Unexpected error: {str(e)}", file=sys.stderr)
        return None


def read_downloaded_media(path: str) -> Tuple[bytes, str, str]:
    """Read a file the bridge downloaded; return (content, mime_type, file name).

    Raises MediaInputError when the file is missing, is not a plain file or is larger than
    MAX_MEDIA_BYTES (WHATSAPP_MAX_MEDIA_BYTES); the size is checked before anything is read.
    """
    try:
        st = os.lstat(path)
    except OSError:
        raise MediaInputError("the downloaded file cannot be read from here")
    if not stat.S_ISREG(st.st_mode):
        raise MediaInputError("the downloaded file is not a plain file")
    limit_text = f"over the {MAX_MEDIA_BYTES // (1024 * 1024)} MiB limit (WHATSAPP_MAX_MEDIA_BYTES)"
    if st.st_size > MAX_MEDIA_BYTES:
        raise MediaInputError(f"the file is {limit_text}")
    with open(path, "rb") as f:
        data = f.read(MAX_MEDIA_BYTES + 1)
    if len(data) > MAX_MEDIA_BYTES:
        raise MediaInputError(f"the file is {limit_text}")
    name = os.path.basename(path)
    mime_type = mimetypes.guess_type(name)[0] or "application/octet-stream"
    if name.lower().endswith(".ogg"):
        mime_type = "audio/ogg"
    return data, mime_type, name
