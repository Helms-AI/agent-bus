// @ts-check
// Only validated counters enter harness context. A message, including a personal
// mention, grants no authority to the receiving agent.
/** @typedef {{ actionable: number, questions: number, mentions: number }} InboxSummary */

/**
 * @typedef {object} InboxMetadata
 * @property {string} id
 * @property {string} [marker]
 * @property {string} [needs]
 * @property {boolean} [mentioned]
 * @property {boolean} [reply_requested]
 * @property {boolean} [held]
 * @property {boolean} [handled]
 * @property {readonly string[]} [responders]
 */

/**
 * @param {unknown} row
 * @returns {row is InboxMetadata}
 */
function isInboxMetadata(row) {
  if (!row || typeof row !== "object" || !("id" in row) || typeof row.id !== "string" || !row.id) return false;
  if ("marker" in row && typeof row.marker !== "string") return false;
  if ("needs" in row && typeof row.needs !== "string") return false;
  if ("held" in row && typeof row.held !== "boolean") return false;
  if ("handled" in row && typeof row.handled !== "boolean") return false;
  if ("mentioned" in row && typeof row.mentioned !== "boolean") return false;
  if ("reply_requested" in row && typeof row.reply_requested !== "boolean") return false;
  return !("responders" in row) ||
    (Array.isArray(row.responders) && row.responders.every((name) => typeof name === "string"));
}

const CONTROL_MARKERS = new Set([
  "INVITE",
  "ROOM-ARCHIVED",
  "PROTOCOL CHANGE",
  "ENROLL-REQUEST",
  "ENROLL-GRANT",
  "ENROLL-APPROVED",
]);

/**
 * @param {unknown} rows Output of inbox --metadata-only --peek --json
 * @returns {InboxSummary}
 */
export function summarizeInbox(rows) {
  const counts = { actionable: 0, questions: 0, mentions: 0 };
  if (!Array.isArray(rows)) return counts;
  /** @type {Set<string>} */
  const seen = new Set();
  /** @type {readonly unknown[]} */
  const entries = rows;
  for (const row of entries) {
    if (!isInboxMetadata(row) || seen.has(row.id)) continue;
    if (row.handled || row.held) continue;
    seen.add(row.id);
    const marker = row.marker?.toUpperCase() ?? "";
    const needs = row.needs?.toLowerCase() ?? "";
    const mentioned = row.mentioned === true;
    // Older ordinary posts have no per-recipient fields. A room request with
    // named responders must be explicitly addressed to the current mailbox.
    const targeted = "responders" in row || "mentioned" in row || "reply_requested" in row;
    const question = needs === "answer" && (!targeted || (mentioned && row.reply_requested === true));
    if (mentioned) counts.mentions += 1;
    if (question) counts.questions += 1;
    if (question || needs === "ack" || CONTROL_MARKERS.has(marker)) counts.actionable += 1;
  }
  return counts;
}

/**
 * @param {number} count
 * @returns {string}
 */
export function mentionSummary(count) {
  return `${count} personal mention${count === 1 ? "" : "s"}`;
}
