package mcp

// Only idempotent broadcast notes use the subscription transport. Other
// sends, including DMs and replies, keep their normal client lifecycle.
func isRoomNote(args map[string]any) bool {
	room := strVal(args["room"])
	marker := strVal(args["marker"])
	return room != "" && room == strVal(args["to"]) && strVal(args["submission_id"]) != "" &&
		(marker == "PROGRESS" || marker == "NOTE") && strVal(args["needs"]) == "none" && strVal(args["reply_to"]) == ""
}
