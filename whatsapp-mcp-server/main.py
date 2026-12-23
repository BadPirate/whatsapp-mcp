import base64
import json
import os
from urllib.parse import quote
from typing import Annotated, List, Dict, Any, Optional
from mcp.server.mcpserver import MCPServer
from mcp.types import BlobResourceContents, CallToolResult, EmbeddedResource, TextContent, ToolAnnotations
from pydantic import BaseModel, Field
from whatsapp import Chat, Contact, MessageContext
from whatsapp import (
    search_contacts as whatsapp_search_contacts,
    list_messages as whatsapp_list_messages,
    list_chats as whatsapp_list_chats,
    get_chat as whatsapp_get_chat,
    get_direct_chat_by_contact as whatsapp_get_direct_chat_by_contact,
    get_contact_chats as whatsapp_get_contact_chats,
    get_last_interaction as whatsapp_get_last_interaction,
    get_message_context as whatsapp_get_message_context,
    send_message_full as whatsapp_send_message,
    send_file_full as whatsapp_send_file,
    send_album as whatsapp_send_album,
    send_audio_message_full as whatsapp_audio_voice_message,
    download_media as whatsapp_download_media,
    read_downloaded_media,
    ALBUM_MAX_IMAGES,
    ALBUM_MIN_IMAGES,
    MediaInputError,
    react_to_message as whatsapp_react_to_message,
    edit_message as whatsapp_edit_message,
    revoke_message as whatsapp_revoke_message,
    request_chat_history as whatsapp_request_chat_history,
    list_contacts as whatsapp_list_contacts,
    check_numbers_on_whatsapp as whatsapp_check_numbers,
    set_contact_name as whatsapp_set_contact_name,
)

# Initialize the MCP server
mcp = MCPServer("whatsapp")

# With WHATSAPP_MCP_READ_ONLY=1 the tools that send messages are not exposed to the model
READ_ONLY = os.environ.get("WHATSAPP_MCP_READ_ONLY", "").strip().lower() in ("1", "true", "yes", "on")


def send_tool(**tool_kwargs):
    """Register a tool that sends messages or changes data, unless read-only mode is enabled."""
    if READ_ONLY:
        return lambda func: func
    return mcp.tool(**tool_kwargs)

@mcp.tool()
def search_contacts(query: str) -> List[Contact]:
    """Search WhatsApp contacts by name or phone number.
    
    Args:
        query: Search term to match against contact names or phone numbers
    """
    contacts = whatsapp_search_contacts(query)
    return contacts

@mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=False))
def list_contacts(
    query: str = "",
    limit: Annotated[int, Field(ge=1, le=200, description="Contacts per page, 1 to 200")] = 50,
    page: Annotated[int, Field(ge=0, description="Page number, starting at 0")] = 0,
) -> Dict[str, Any]:
    """List WhatsApp contacts with every name the bridge holds for each.

    Each contact has: jid, phone_number (when known), name (the one shown: local, else saved,
    else push, else business), local_name (set with set_contact_name), saved_name (from the
    phone's address book, synced by WhatsApp), push_name (the name the person chose for
    themselves) and business_name. Sorted by name. Use check_whatsapp_numbers to ask whether
    a number is registered on WhatsApp.

    Args:
        query: Optional text matched against any of the names and the phone number
        limit: Contacts per page, 1 to 200 (default 50)
        page: Page number, starting at 0
    """
    success, body = whatsapp_list_contacts(query, limit, page)
    if not success:
        return {"success": False, "message": body.get("message", "Unknown error")}
    return {"success": True, "contacts": body.get("contacts", [])}

@mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def check_whatsapp_numbers(
    phone_numbers: Annotated[List[str], Field(min_length=1, max_length=20, description="1 to 20 phone numbers in international format")],
) -> Dict[str, Any]:
    """Check whether phone numbers are registered on WhatsApp, before messaging them.

    Asks WhatsApp's servers; nothing is sent to the numbers. Each result has query,
    is_on_whatsapp, and for a registered number its jid, phone_number and, for a business,
    verified_name. A number that is not valid international format gets an error entry.

    Args:
        phone_numbers: 1 to 20 numbers in international format with the country code,
            such as "+31612345670" (spaces, dashes and brackets are ignored)
    """
    success, body = whatsapp_check_numbers(phone_numbers)
    if not success:
        return {"success": False, "message": body.get("message", "Unknown error")}
    return {"success": True, "results": body.get("results", [])}

@send_tool(annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=True, openWorldHint=False))
def set_contact_name(contact: str, name: str) -> Dict[str, Any]:
    """Save or rename a contact in this server's own contact names.

    The name is kept by the bridge and shown by list_chats, search_contacts, list_messages
    and list_contacts instead of the saved or push name. It does NOT change the phone's
    address book or WhatsApp: the person's phone never sees it. Use an empty name to remove it.

    Args:
        contact: A phone number in international format ("+31612345670") or a person's JID
            ("31612345670@s.whatsapp.net" or "...@lid"); groups cannot be named here
        name: The name to show, at most 100 characters (for example "Thermo (water heater)");
            exactly empty to remove the local name; a name of only white space is refused
    """
    success, status_message = whatsapp_set_contact_name(contact, name)
    return {"success": success, "message": status_message}

@mcp.tool()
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
    """Get WhatsApp messages matching specified criteria with optional context.

    Returns formatted text, one message per line, with each message's ID, then a note on how
    complete the stored history is. The history may be incomplete: messages from before the
    bridge stored them, or sent while it was offline, can be missing (request_chat_history asks
    the phone for them), so never tell the owner "you never sent X" from an absence here; say
    it is not in the stored history.

    Args:
        after: Optional ISO-8601 formatted string to only return messages after this date
        before: Optional ISO-8601 formatted string to only return messages before this date
        sender_phone_number: Optional phone number to filter messages by sender
        chat_jid: Optional chat JID to filter messages by chat
        query: Optional search term to filter messages by content
        limit: Maximum number of messages to return (default 20)
        page: Page number for pagination (default 0)
        include_context: Whether to include messages before and after matches (default True)
        context_before: Number of messages to include before each match (default 1)
        context_after: Number of messages to include after each match (default 1)
    """
    messages = whatsapp_list_messages(
        after=after,
        before=before,
        sender_phone_number=sender_phone_number,
        chat_jid=chat_jid,
        query=query,
        limit=limit,
        page=page,
        include_context=include_context,
        context_before=context_before,
        context_after=context_after
    )
    return messages

@mcp.tool()
def list_chats(
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active"
) -> List[Chat]:
    """Get WhatsApp chats matching specified criteria.
    
    Args:
        query: Optional search term to filter chats by name or JID
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
        include_last_message: Whether to include the last message in each chat (default True)
        sort_by: Field to sort results by, either "last_active" or "name" (default "last_active")
    """
    chats = whatsapp_list_chats(
        query=query,
        limit=limit,
        page=page,
        include_last_message=include_last_message,
        sort_by=sort_by
    )
    return chats

@mcp.tool()
def get_chat(chat_jid: str, include_last_message: bool = True) -> Optional[Chat]:
    """Get WhatsApp chat metadata by JID.
    
    Args:
        chat_jid: The JID of the chat to retrieve
        include_last_message: Whether to include the last message (default True)
    """
    chat = whatsapp_get_chat(chat_jid, include_last_message)
    return chat

@mcp.tool()
def get_direct_chat_by_contact(sender_phone_number: str) -> Optional[Chat]:
    """Get WhatsApp chat metadata by sender phone number.
    
    Args:
        sender_phone_number: The phone number to search for
    """
    chat = whatsapp_get_direct_chat_by_contact(sender_phone_number)
    return chat

@mcp.tool()
def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> List[Chat]:
    """Get all WhatsApp chats involving the contact.
    
    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    chats = whatsapp_get_contact_chats(jid, limit, page)
    return chats

@mcp.tool()
def get_last_interaction(jid: str) -> Optional[str]:
    """Get most recent WhatsApp message involving the contact.
    
    Args:
        jid: The JID of the contact to search for
    """
    message = whatsapp_get_last_interaction(jid)
    return message

@mcp.tool()
def get_message_context(
    message_id: str,
    before: int = 5,
    after: int = 5
) -> MessageContext:
    """Get context around a specific WhatsApp message.
    
    Args:
        message_id: The ID of the message to get context for
        before: Number of messages to include before the target message (default 5)
        after: Number of messages to include after the target message (default 5)
    """
    context = whatsapp_get_message_context(message_id, before, after)
    return context

@mcp.tool(annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def request_chat_history(
    chat_jid: Annotated[str, Field(description="The chat's JID, as list_chats or list_messages give it (a @lid, @s.whatsapp.net or @g.us address)")],
    pages: Annotated[int, Field(ge=1, le=20, description="Pages of 50 messages to ask for, newest first")] = 4,
    before_message_id: Annotated[Optional[str], Field(description="Start before this stored message instead of the chat's newest")] = None,
    message_ids: Annotated[Optional[List[str]], Field(max_length=50, description="Ids of this chat's messages to fetch by id, such as a message_id send_message gave")] = None,
) -> Dict[str, Any]:
    """Fetch a WhatsApp chat's missing messages from the owner's phone (history backfill).

    Use it when a chat's stored history has gaps: messages the owner sent from the phone or
    through this server before they were stored, or anything from while the bridge was offline.
    Two ways, both at once:
    - By id, for messages newer than the newest stored one too: the bridge asks the phone for
      each message of the chat it knows the id of but has not stored (ids WhatsApp's session
      kept when the message arrived, ids that stored replies quote, and message_ids).
    - By page: the 50 messages before the chat's newest stored message (or before_message_id),
      then page after page further back. WhatsApp only counts back from a message the phone
      knows, so a page never reaches past the newest stored message.
    A message the bridge sent before it stored its sends is found only by its id (message_ids),
    or by a page once a later message of the chat is stored.

    Nothing is sent to the chat or its members. The phone must be online; the answers take a
    minute or so, so read the chat again with list_messages after that.

    Returns success, a status message, the chat JID it is stored under, the message it counts
    back from and how many messages it asked for by id.
    """
    success, body = whatsapp_request_chat_history(chat_jid, pages, before_message_id or "", message_ids or [])
    return {"success": success, **body}


def _sent(success: bool, message: str, message_id: str) -> Dict[str, Any]:
    """The answer of a send tool; message_id is left out when the bridge gave none."""
    answer: Dict[str, Any] = {"success": success, "message": message}
    if message_id:
        answer["message_id"] = message_id
    return answer

@send_tool()
def send_message(
    recipient: str,
    message: str,
    reply_to_message_id: Optional[str] = None,
    reply_to_sender_jid: Optional[str] = None,
    mentions: Optional[List[str]] = None,
) -> Dict[str, Any]:
    """Send a WhatsApp message to a person or group. For group chats use the JID.

    Args:
        recipient: The recipient - either a phone number with country code but no + or other symbols,
                 or a JID (e.g., "123456789@s.whatsapp.net" or a group JID like "123456789@g.us")
        message: The message text to send
        reply_to_message_id: Optional message id to quote-reply to. The id can be obtained
                 from list_messages or get_message_context (the `id` field). Passing this
                 makes the outbound message appear as a reply in the recipient's chat.
        reply_to_sender_jid: JID of the original message's sender. Required for group
                 replies (WhatsApp needs to know whose message you're quoting); optional
                 for direct chats.
        mentions: Optional list of people to @mention, as phone numbers (country code, no +)
                 or JIDs. Also put "@<number>" for each of them in the message text,
                 otherwise WhatsApp does not highlight the mention.

    Returns:
        A dictionary containing success status and a status message
    """
    # Validate input
    if not recipient:
        return {
            "success": False,
            "message": "Recipient must be provided"
        }

    success, status_message, message_id = whatsapp_send_message(
        recipient,
        message,
        reply_to_message_id=reply_to_message_id,
        reply_to_sender_jid=reply_to_sender_jid,
        mentions=mentions,
    )
    return _sent(success, status_message, message_id)

@send_tool()
def send_file(
    recipient: str,
    media_path: Optional[str] = None,
    caption: str = "",
    media_base64: Optional[str] = None,
    filename: Optional[str] = None,
    mime_type: Optional[str] = None,
) -> Dict[str, Any]:
    """Send a file such as a picture, raw audio, video or document via WhatsApp to the specified recipient. For group messages use the JID. Optionally include a caption that appears attached to the media in WhatsApp.

    Give the file either as media_path (a path on the bridge's machine) or as media_base64;
    exactly one of the two. media_base64 needs no shared folder: it is written to a private
    temporary folder for the send and removed after.

    Args:
        recipient: The recipient - either a phone number with country code but no + or other symbols,
                 or a JID (e.g., "123456789@s.whatsapp.net" or a group JID like "123456789@g.us")
        media_path: The absolute path to the media file to send (image, video, document), inside the bridge's media folder. Not together with media_base64.
        caption: Optional text caption that appears attached to the media (default empty). Captions on documents may not be shown on all WhatsApp clients.
        media_base64: The file's content as standard base64 (at most 64 MiB decoded by default), such as a file handle a gateway puts in (for a text file, ask the gateway for base64, not its text). Not together with media_path.
        filename: With media_base64: the file's name with its extension (for example "photo.jpg"); the extension decides how it is sent and the name shows on documents. Optional for a picture, video, audio or PDF, whose type is read from the content.
        mime_type: With media_base64: optional, the file's type (for example "image/jpeg"), used only to find an extension when filename has none.

    Returns:
        A dictionary containing success status, a status message and, when sent, message_id
    """
    success, status_message, message_id = whatsapp_send_file(
        recipient, media_path or "", caption, media_base64 or "", filename or "", mime_type or ""
    )
    return _sent(success, status_message, message_id)

class AlbumImage(BaseModel):
    """One image of an album: exactly one of media_path and media_base64."""

    media_path: Optional[str] = Field(None, description="The absolute path to the image, inside the bridge's media folder")
    media_base64: Optional[str] = Field(None, description="The image's content as standard base64, such as a file handle a gateway puts in")
    filename: Optional[str] = Field(None, description="With media_base64: optional, the file's name with its extension")
    mime_type: Optional[str] = Field(None, description="With media_base64: optional, the file's type (for example \"image/jpeg\")")


@send_tool()
def send_album(
    recipient: str,
    images: Annotated[List[AlbumImage], Field(min_length=ALBUM_MIN_IMAGES, max_length=ALBUM_MAX_IMAGES)],
    caption: str = "",
) -> Dict[str, Any]:
    """Send 2 to 30 images as one WhatsApp album, grouped the way the phone app groups them. For group messages use the JID.

    Only JPEG, PNG, GIF and WebP images; use send_file for a single image or any other file.

    Args:
        recipient: The recipient - either a phone number with country code but no + or other symbols,
                 or a JID (e.g., "123456789@s.whatsapp.net" or a group JID like "123456789@g.us")
        images: The images in the order to show them, each given like send_file's file: media_path or
                 media_base64 (exactly one), and with media_base64 optionally filename and mime_type.
        caption: Optional text for the album (default empty). WhatsApp keeps it on the first image.

    Returns:
        A dictionary containing success status, a status message and, for what was sent, message_id (the
        album itself) and message_ids (its images, in order). When success is false but message_ids is
        there, part of the album was sent: do not send the whole album again.
    """
    success, answer = whatsapp_send_album(recipient, [i.model_dump() for i in images], caption)
    return {"success": success, **answer}

@send_tool()
def send_audio_message(
    recipient: str,
    media_path: Optional[str] = None,
    media_base64: Optional[str] = None,
    filename: Optional[str] = None,
    mime_type: Optional[str] = None,
) -> Dict[str, Any]:
    """Send any audio file as a WhatsApp audio message to the specified recipient. For group messages use the JID. If it errors due to ffmpeg not being installed, use send_file instead.

    Give the audio either as media_path or as media_base64; exactly one of the two.

    Args:
        recipient: The recipient - either a phone number with country code but no + or other symbols,
                 or a JID (e.g., "123456789@s.whatsapp.net" or a group JID like "123456789@g.us")
        media_path: The absolute path to the audio file to send (will be converted to Opus .ogg if it's not a .ogg file). Not together with media_base64.
        media_base64: The audio's content as standard base64 (at most 64 MiB decoded by default), such as a file handle a gateway puts in. Not together with media_path.
        filename: With media_base64: the file's name with its extension (for example "voice.m4a"). Optional when the type can be read from the content (ogg, mp3, m4a, wav).
        mime_type: With media_base64: optional, the file's type, used only to find an extension when filename has none.

    Returns:
        A dictionary containing success status, a status message and, when sent, message_id
    """
    success, status_message, message_id = whatsapp_audio_voice_message(
        recipient, media_path or "", media_base64 or "", filename or "", mime_type or ""
    )
    return _sent(success, status_message, message_id)

@mcp.tool()
def download_media(
    message_id: str,
    chat_jid: str,
    include_content: Annotated[
        bool,
        Field(description="Also return the file itself as an embedded resource (default true). False returns only the path."),
    ] = True,
) -> Annotated[CallToolResult, Dict[str, Any]]:
    """Download media from a WhatsApp message and get the file itself.

    The answer holds the file as an embedded resource (base64 blob, mime type, name), so a client
    that cannot reach this machine's disk still gets the file, and the JSON fields success,
    message, file_path, content_included, mime_type, size and filename. A file over
    WHATSAPP_MAX_MEDIA_BYTES (64 MiB by default) is saved but not embedded: only the path comes
    back, with content_included false and a content_note.

    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message
        include_content: Set false to get only the local file path, as before
    """
    file_path = whatsapp_download_media(message_id, chat_jid)

    if not file_path:
        data: Dict[str, Any] = {"success": False, "message": "Failed to download media"}
        return CallToolResult(content=[TextContent(type="text", text=json.dumps(data, indent=2))], structured_content={"result": data})

    data = {"success": True, "message": "Media downloaded successfully", "file_path": file_path}
    blocks: List[Any] = []
    if include_content:
        try:
            content, mime_type, name = read_downloaded_media(file_path)
        except MediaInputError as e:
            data["content_included"] = False
            data["content_note"] = str(e)
        else:
            data.update(content_included=True, mime_type=mime_type, size=len(content), filename=name)
            blocks.append(
                EmbeddedResource(
                    type="resource",
                    resource=BlobResourceContents(
                        uri=f"whatsapp-media:///{quote(message_id, safe='')}/{quote(name, safe='')}",
                        mime_type=mime_type,
                        blob=base64.b64encode(content).decode("ascii"),
                    ),
                )
            )
    else:
        data["content_included"] = False
    return CallToolResult(content=[TextContent(type="text", text=json.dumps(data, indent=2)), *blocks], structured_content={"result": data})

@send_tool()
def react_to_message(message_id: str, chat_jid: str, emoji: str) -> Dict[str, Any]:
    """React to a WhatsApp message with an emoji.

    Args:
        message_id: The ID of the message to react to
        chat_jid: The JID of the chat containing the message
        emoji: The emoji to react with (e.g., "❤️", "👍", "😂"). Use empty string to remove reaction.

    Returns:
        A dictionary containing success status and a status message
    """
    success, status_message = whatsapp_react_to_message(message_id, chat_jid, emoji)
    return {
        "success": success,
        "message": status_message
    }


@send_tool(annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=True, openWorldHint=True))
def edit_message(
    chat_jid: Annotated[str, Field(description="The chat's JID, as list_messages gives it")],
    message_id: Annotated[str, Field(description="The id of your own message to edit (send_message answers it as message_id)")],
    new_text: Annotated[str, Field(min_length=1, max_length=65536, description="The message's new text")],
) -> Dict[str, Any]:
    """Edit (correct) one of your own sent WhatsApp text messages, for everyone in the chat.

    WhatsApp allows an edit only within 20 minutes of sending, only of your own messages, and
    only of text messages (not media). The message must be in the stored history.
    Recipients see the new text marked as edited; the stored history gets the new text too.

    Returns success and a status message.
    """
    success, status_message = whatsapp_edit_message(chat_jid, message_id, new_text)
    return {"success": success, "message": status_message}


@send_tool(annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=True, openWorldHint=True))
def revoke_message(
    chat_jid: Annotated[str, Field(description="The chat's JID, as list_messages gives it")],
    message_id: Annotated[str, Field(description="The id of the message to delete")],
) -> Dict[str, Any]:
    """Delete (revoke) a WhatsApp message for everyone in the chat. Cannot be undone.

    Your own messages, or, in a group where you are an admin, someone else's. WhatsApp only
    deletes for everyone within about two days of sending. The message must be in the stored
    history; there it becomes "[message deleted]".

    Returns success and a status message.
    """
    success, status_message = whatsapp_revoke_message(chat_jid, message_id)
    return {"success": success, "message": status_message}


if __name__ == "__main__":
    # Initialize and run the server
    mcp.run(transport='stdio')
