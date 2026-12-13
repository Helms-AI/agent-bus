// @ts-check

/**
 * Keep all eight words valid and change only the last one so a partial
 * comparison would incorrectly accept the answer.
 * @param {string} fingerprint Canonical hyphenated words from the request.
 * @returns {string[]}
 */
export function mismatchedWords(fingerprint) {
  const words = fingerprint.split('-');
  words[words.length - 1] = words.at(-1) === 'birch' ? 'bear' : 'birch';
  return words;
}
