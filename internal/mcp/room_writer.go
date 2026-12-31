package mcp

// Only idempotent broadcast notes use the subscription transport. Other
// sends, including DMs and replies, keep their normal client lifecycle.
func isRoomNote(args map[string]any) bool {
	room := strVal(args["room"])
	marker := strVal(args["marker"])
	return room != "" && room == strVal(args["to"]) && strVal(args["submission_id"]) != "" &&
		(marker == "PROGRESS" || marker == "NOTE") && strVal(args["needs"]) == "none" && strVal(args["reply_to"]) == ""
}

// Only scoped, non-mutating refresh calls share the subscribed transport.
// Explicitly unregistered calls cannot use an operator session.
func usesRoomFeed(name string, args map[string]any) bool {
	if boolArg(args["no_register"]) {
		return false
	}
	switch name {
	case "send":
		return isRoomNote(args)
	case "room_updates", "room_sent", "room_submission_status", "room_list":
		return true
	case "room_members", "room_roster", "room_invite_candidates", "reactions":
		return strVal(args["room"]) != ""
	case "identity_list":
		kind := strVal(args["actor_kind"])
		return len(args) == 1 && (kind == "operator" || kind == "agent")
	case "inbox":
		return strVal(args["room"]) != "" && boolArg(args["peek"]) && boolArg(args["latest"])
	}
	return false
}
