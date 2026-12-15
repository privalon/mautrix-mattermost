// Copyright 2024-2026 Remi Philippe
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package connector

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"
)

// HandleMatrixMessage handles a message sent from Matrix to Mattermost.
func (m *MattermostClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	if !m.IsLoggedIn() {
		return nil, bridgev2.ErrNotLoggedIn
	}

	// Check if the real sender has a puppet Mattermost client.
	// If so, post as that puppet instead of the relay account.
	postClient, senderID := m.resolvePostClient(msg.OrigSender, msg.Event)

	channelID := ParsePortalID(msg.Portal.ID)
	content := msg.Content

	post := &model.Post{
		ChannelId: channelID,
	}

	switch content.MsgType {
	case event.MsgText, event.MsgNotice, event.MsgEmote:
		text := matrixfmtParse(m.matrixContentForMattermost(ctx, content))
		if content.MsgType == event.MsgEmote {
			text = "/me " + text
		}
		post.Message = text

	case event.MsgImage, event.MsgVideo, event.MsgAudio, event.MsgFile:
		fileID, err := m.uploadMatrixMedia(ctx, postClient, msg)
		if err != nil {
			return nil, fmt.Errorf("failed to upload media: %w", err)
		}
		post.FileIds = []string{fileID}
		if voiceType := m.connector.Config.VoicePostType; voiceType != "" && content.MSC3245Voice != nil {
			// Post as the Mattermost voice plugin's own message type.
			props, secs := buildMMVoiceProps(content)
			post.Type = voiceType
			post.Message = voiceLabel(secs)
			post.AddProp("voice", props)
		} else if content.Body != "" && content.Body != content.GetFileName() {
			post.Message = content.Body
		}

	default:
		return nil, fmt.Errorf("unsupported message type: %s", content.MsgType)
	}

	// Handle replies.
	if msg.ReplyTo != nil {
		post.RootId = resolveThreadRoot(ctx, postClient, ParseMessageID(msg.ReplyTo.ID))
	}

	// Tag the post so its WebSocket echo is recognised and skipped, without
	// also dropping the user's own posts from other Mattermost clients. Only
	// needed (and only meaningful) when posting as the logged-in user.
	if postClient == m.client {
		post.PendingPostId = model.NewId()
		m.rememberPendingPost(post.PendingPostId)
	}

	createdPost, _, err := postClient.CreatePost(ctx, post)
	if err != nil {
		return nil, fmt.Errorf("failed to create post: %w", err)
	}

	return &bridgev2.MatrixMessageResponse{
		DB: &database.Message{
			ID:       MakeMessageID(createdPost.Id),
			SenderID: MakeUserID(senderID),
		},
	}, nil
}

// resolvePostClient returns the Mattermost API client and user ID to use for
// posting a message. If the original Matrix sender has a puppet client
// configured (i.e. a dedicated Mattermost bot account), that client is used.
// Otherwise falls back to the default relay client.
func (m *MattermostClient) resolvePostClient(origSender *bridgev2.OrigSender, evt *event.Event) (*model.Client4, string) {
	m.connector.puppetMu.RLock()
	defer m.connector.puppetMu.RUnlock()

	// Check OrigSender first (set by bridgev2 for relayed messages).
	if origSender != nil {
		if puppet, ok := m.connector.Puppets[origSender.UserID]; ok {
			m.log.Debug().
				Str("mxid", string(origSender.UserID)).
				Str("mm_username", puppet.Username).
				Msg("Using puppet client for message")
			return puppet.Client, puppet.UserID
		}
	}

	// Also check raw event sender (covers non-relay cases).
	if evt != nil && evt.Sender != "" {
		if puppet, ok := m.connector.Puppets[evt.Sender]; ok {
			m.log.Debug().
				Str("mxid", string(evt.Sender)).
				Str("mm_username", puppet.Username).
				Msg("Using puppet client for message (via event sender)")
			return puppet.Client, puppet.UserID
		}
	}

	return m.client, m.userID
}

// HandleMatrixEdit handles an edit sent from Matrix.
func (m *MattermostClient) HandleMatrixEdit(ctx context.Context, msg *bridgev2.MatrixEdit) error {
	if !m.IsLoggedIn() {
		return bridgev2.ErrNotLoggedIn
	}

	postID := ParseMessageID(msg.EditTarget.ID)
	text := matrixfmtParse(m.matrixContentForMattermost(ctx, msg.Content))

	patch := &model.PostPatch{
		Message: &text,
	}

	// Edit with the client that authored the post: Mattermost only lets an
	// author (or an admin) patch a post, so a post created by a puppet bot
	// cannot be edited through the relay account.
	editClient, _ := m.resolvePostClient(msg.OrigSender, msg.Event)
	_, _, err := editClient.PatchPost(ctx, postID, patch)
	if err != nil {
		return fmt.Errorf("failed to edit post: %w", err)
	}

	return nil
}

// HandleMatrixMessageRemove handles a message deletion from Matrix.
func (m *MattermostClient) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	if !m.IsLoggedIn() {
		return bridgev2.ErrNotLoggedIn
	}

	postID := ParseMessageID(msg.TargetMessage.ID)
	_, err := m.client.DeletePost(ctx, postID)
	if err != nil {
		return fmt.Errorf("failed to delete post: %w", err)
	}
	return nil
}

// PreHandleMatrixReaction validates a reaction before sending.
func (m *MattermostClient) PreHandleMatrixReaction(_ context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	emojiID := emojiToReaction(msg.Content.RelatesTo.Key)
	return bridgev2.MatrixReactionPreResponse{
		SenderID: MakeUserID(m.userID),
		EmojiID:  MakeEmojiID(emojiID),
		Emoji:    msg.Content.RelatesTo.Key,
	}, nil
}

// HandleMatrixReaction sends a reaction to Mattermost.
func (m *MattermostClient) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (reaction *database.Reaction, err error) {
	if !m.IsLoggedIn() {
		return nil, bridgev2.ErrNotLoggedIn
	}

	postID := ParseMessageID(msg.TargetMessage.ID)
	emojiName := ParseEmojiID(msg.PreHandleResp.EmojiID)

	mmReaction := &model.Reaction{
		UserId:    m.userID,
		PostId:    postID,
		EmojiName: emojiName,
	}

	_, _, err = m.client.SaveReaction(ctx, mmReaction)
	if err != nil {
		return nil, fmt.Errorf("failed to save reaction: %w", err)
	}

	return &database.Reaction{
		EmojiID: MakeEmojiID(emojiName),
	}, nil
}

// HandleMatrixReactionRemove removes a reaction in Mattermost.
func (m *MattermostClient) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	if !m.IsLoggedIn() {
		return bridgev2.ErrNotLoggedIn
	}

	postID := ParseMessageID(msg.TargetReaction.MessageID)
	emojiName := ParseEmojiID(msg.TargetReaction.EmojiID)

	_, err := m.client.DeleteReaction(ctx, &model.Reaction{
		UserId:    m.userID,
		PostId:    postID,
		EmojiName: emojiName,
	})
	if err != nil {
		return fmt.Errorf("failed to remove reaction: %w", err)
	}
	return nil
}

// HandleMatrixReadReceipt marks a channel as viewed in Mattermost.
func (m *MattermostClient) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	if !m.IsLoggedIn() {
		return bridgev2.ErrNotLoggedIn
	}

	channelID := ParsePortalID(msg.Portal.ID)
	_, _, err := m.client.ViewChannel(ctx, m.userID, &model.ChannelView{
		ChannelId: channelID,
	})
	if err != nil {
		return fmt.Errorf("failed to mark channel as viewed: %w", err)
	}
	return nil
}

// HandleMatrixTyping sends a typing indicator to Mattermost.
func (m *MattermostClient) HandleMatrixTyping(ctx context.Context, msg *bridgev2.MatrixTyping) error {
	if !m.IsLoggedIn() {
		return bridgev2.ErrNotLoggedIn
	}

	channelID := ParsePortalID(msg.Portal.ID)

	_, err := m.client.PublishUserTyping(ctx, m.userID, model.TypingRequest{
		ChannelId: channelID,
	})
	if err != nil {
		m.log.Debug().Err(err).Msg("Failed to send typing indicator")
	}
	return nil
}

// uploadMatrixMedia downloads media from Matrix and uploads it to Mattermost.
func (m *MattermostClient) uploadMatrixMedia(ctx context.Context, client *model.Client4, msg *bridgev2.MatrixMessage) (string, error) {
	content := msg.Content

	data, err := msg.Portal.Bridge.Bot.DownloadMedia(ctx, content.URL, content.File)
	if err != nil {
		return "", fmt.Errorf("failed to download Matrix media: %w", err)
	}

	channelID := ParsePortalID(msg.Portal.ID)
	filename := fileNameWithExt(content.GetFileName(), content)
	if m.connector.Config.VoicePostType != "" && content.MSC3245Voice != nil {
		filename = voiceFileName(content.GetFileName(), content, time.Now())
	}

	// Upload with the same client that will create the post: Mattermost only
	// lets a post attach files created by its own author, so a file uploaded
	// by the relay account is silently dropped from a puppet's post.
	fileUploadResp, _, err := client.UploadFile(ctx, data, channelID, filename)
	if err != nil {
		return "", fmt.Errorf("failed to upload to Mattermost: %w", err)
	}

	if len(fileUploadResp.FileInfos) == 0 {
		return "", fmt.Errorf("no file info returned from upload")
	}

	return fileUploadResp.FileInfos[0].Id, nil
}

// emojiToReaction converts a Unicode emoji to a Mattermost emoji name.
func emojiToReaction(emoji string) string {
	reverseMap := map[string]string{
		"\U0001f44d":   "+1",
		"\U0001f44e":   "-1",
		"\u2764\ufe0f": "heart",
		"\U0001f604":   "smile",
		"\U0001f606":   "laughing",
		"\U0001f44b":   "wave",
		"\U0001f44f":   "clap",
		"\U0001f525":   "fire",
		"\U0001f4af":   "100",
		"\U0001f389":   "tada",
		"\U0001f440":   "eyes",
		"\U0001f914":   "thinking",
		"\u2705":       "white_check_mark",
		"\u274c":       "x",
		"\u26a0\ufe0f": "warning",
		"\U0001f680":   "rocket",
		"\u2b50":       "star",
		"\U0001f64f":   "pray",
	}

	if name, ok := reverseMap[emoji]; ok {
		return name
	}

	// Strip colons for custom emoji names.
	if len(emoji) > 2 && emoji[0] == ':' && emoji[len(emoji)-1] == ':' {
		return emoji[1 : len(emoji)-1]
	}

	// Any other Unicode emoji: look it up in Mattermost's own system emoji
	// table (the same one the server validates reaction names against).
	if name, ok := unicodeToMattermostEmojiName(emoji); ok {
		return name
	}

	return emoji
}

// unicodeToMattermostEmojiName returns the Mattermost system emoji name for a
// Unicode emoji. Matrix clients usually append the variation selector U+FE0F
// to emoji presentation sequences while Mattermost's table sometimes stores the
// bare code point (and vice versa), so both spellings are tried.
func unicodeToMattermostEmojiName(emoji string) (string, bool) {
	if emoji == "" {
		return "", false
	}
	for _, candidate := range []string{emoji, strings.ReplaceAll(emoji, "\ufe0f", ""), emoji + "\ufe0f"} {
		if candidate == "" {
			continue
		}
		if name, count := model.GetEmojiNameFromUnicode(unicodeToEmojiID(candidate)); count > 0 {
			return name, true
		}
	}
	return "", false
}

// unicodeToEmojiID renders a Unicode string the way Mattermost's table keys
// it: lowercase hex code points joined by "-" (e.g. "2764-fe0f").
func unicodeToEmojiID(s string) string {
	parts := make([]string, 0, len(s))
	for _, r := range s {
		// Mattermost zero-pads to at least 4 digits ("00a9-fe0f").
		parts = append(parts, fmt.Sprintf("%04x", r))
	}
	return strings.Join(parts, "-")
}

// resolveThreadRoot returns the post ID to use as RootId when replying to
// targetID. Mattermost only accepts the first post of a thread as RootId:
// replying to a post that is itself a reply is rejected with "Invalid RootId
// parameter", so the target's own RootId has to be used in that case. If the
// target cannot be fetched the ID is passed through unchanged and Mattermost's
// own validation decides.
func resolveThreadRoot(ctx context.Context, client *model.Client4, targetID string) string {
	if client == nil || targetID == "" {
		return targetID
	}
	target, _, err := client.GetPost(ctx, targetID, "")
	if err != nil || target == nil || target.RootId == "" {
		return targetID
	}
	return target.RootId
}

// fileNameWithExt returns name, adding an extension derived from the MIME type
// when it has none (e.g. Element voice messages are named "Voice message"),
// since Mattermost decides how to preview a file from its extension.
func fileNameWithExt(name string, content *event.MessageEventContent) string {
	if name == "" {
		name = "upload"
	}
	if strings.Contains(name, ".") || content.Info == nil {
		return name
	}
	exts := map[string]string{
		"audio/ogg": ".ogg", "audio/opus": ".opus", "audio/mpeg": ".mp3",
		"audio/mp4": ".m4a", "audio/x-m4a": ".m4a", "audio/aac": ".aac",
		"audio/wav": ".wav", "audio/x-wav": ".wav", "audio/webm": ".webm",
		"audio/flac": ".flac", "video/mp4": ".mp4", "video/webm": ".webm",
		"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif",
		"image/webp": ".webp", "application/pdf": ".pdf",
	}
	mt := strings.ToLower(strings.SplitN(content.Info.MimeType, ";", 2)[0])
	if ext, ok := exts[mt]; ok {
		return name + ext
	}
	return name
}
