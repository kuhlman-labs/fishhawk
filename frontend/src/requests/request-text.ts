// Match backend/internal/captainrequest/render.go. React handles HTML escaping.
// A supplied value cannot start a line, reorder text or forge a request glyph.
export function neutralizeInline(value: string): string {
  return value.replace(
    /[\p{Cc}\p{Cf}\u2028\u2029⚑▶]/gu,
    (glyph) => '\\u' + glyph.codePointAt(0)!.toString(16).toUpperCase().padStart(4, '0'),
  );
}

export function segmentValue(value: string): string {
  return neutralizeInline(value).replaceAll('·', '\\u00B7');
}

export function headerValue(value: string): string {
  return segmentValue(value).replaceAll('"', '\\u0022');
}
