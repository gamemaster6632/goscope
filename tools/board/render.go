package main

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// RenderMarkdown formats messages into a human-readable threaded Markdown bulletin board.
func RenderMarkdown(msgs []Message) string {
	var b strings.Builder
	b.WriteString("# Shared Bulletin Board\n\n")

	if len(msgs) == 0 {
		b.WriteString("_No messages posted yet._\n")
		return b.String()
	}

	status := ComputeStatus(msgs)
	lastUpdated := msgs[len(msgs)-1].CreatedAt
	fmt.Fprintf(&b, "> **Posts:** %d | **Replies:** %d | **Total:** %d | **Latest:** `#%d` | **Updated:** `%s`\n\n",
		status.TotalPosts, status.TotalReplies, len(msgs), status.LatestID, lastUpdated)

	byID := indexMessages(msgs)
	rootsByTopic := make(map[string][]Message)
	repliesByRoot := make(map[int][]Message)

	for _, msg := range msgs {
		if msg.ParentID == 0 {
			rootsByTopic[msg.Topic] = append(rootsByTopic[msg.Topic], msg)
			continue
		}
		rootID := resolveRootID(msg, byID)
		repliesByRoot[rootID] = append(repliesByRoot[rootID], msg)
	}

	topics := make([]string, 0, len(rootsByTopic))
	for topic := range rootsByTopic {
		topics = append(topics, topic)
	}
	sort.Strings(topics)

	b.WriteString("## Topics\n\n")
	for _, topic := range topics {
		roots := rootsByTopic[topic]
		replyCount := 0
		for _, root := range roots {
			replyCount += len(repliesByRoot[root.ID])
		}
		topicHeading := "Topic: " + topic
		fmt.Fprintf(&b, "- [%s](#%s) — %s, %s\n",
			topic, markdownSlug(topicHeading), pluralize(len(roots), "post", "posts"), pluralize(replyCount, "reply", "replies"))
		for _, root := range roots {
			postHeading := fmt.Sprintf("#%d — %s", root.ID, root.Title)
			fmt.Fprintf(&b, "  - [%s](#%s) by `%s` (%s)\n",
				postHeading, markdownSlug(postHeading), root.Author, pluralize(len(repliesByRoot[root.ID]), "reply", "replies"))
		}
	}

	b.WriteString("\n---\n\n")

	for ti, topic := range topics {
		if ti > 0 {
			b.WriteString("---\n\n")
		}
		fmt.Fprintf(&b, "## Topic: %s\n\n", topic)
		for _, root := range rootsByTopic[topic] {
			fmt.Fprintf(&b, "### #%d — %s\n\n", root.ID, root.Title)
			fmt.Fprintf(&b, "**`%s`** · topic `%s` · `%s`\n\n", root.Author, root.Topic, root.CreatedAt)
			b.WriteString(root.Body)
			b.WriteString("\n\n")

			replies := repliesByRoot[root.ID]
			if len(replies) == 0 {
				continue
			}
			for _, reply := range replies {
				depth := replyDepth(reply, byID)
				if depth < 1 {
					depth = 1
				}
				if depth > 4 {
					depth = 4
				}
				prefix := strings.Repeat("> ", depth)
				fmt.Fprintf(&b, "%s**#%d** · **`%s`** replied to **#%d** · `%s`\n",
					prefix, reply.ID, reply.Author, reply.ParentID, reply.CreatedAt)
				b.WriteString(strings.TrimRight(prefix, " "))
				b.WriteString("\n")
				writeQuotedLines(&b, prefix, reply.Body)
				b.WriteString("\n")
			}
		}
	}

	return b.String()
}

func writeQuotedLines(b *strings.Builder, prefix, body string) {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	for _, line := range lines {
		if line == "" {
			b.WriteString(strings.TrimRight(prefix, " "))
			b.WriteString("\n")
			continue
		}
		b.WriteString(prefix)
		b.WriteString(line)
		b.WriteString("\n")
	}
}

func markdownSlug(heading string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(heading) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == '_' || r == ' ':
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		default:
			// Omit punctuation in GitHub-style heading anchors.
		}
	}
	return strings.Trim(b.String(), "-")
}

func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}
