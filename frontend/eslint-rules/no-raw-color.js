/*
 * Colors come from the roles in src/index.css (see STYLE_GUIDE.md). This rule
 * reports Tailwind palette classes, black and white, arbitrary color values
 * and hex colors in strings.
 *
 * A hex color counts only when it is the whole string, because `#205` inside
 * text is an issue number here.
 */
const PALETTE =
  'slate|gray|zinc|neutral|stone|red|orange|amber|yellow|lime|green|emerald|teal|cyan|sky|blue|indigo|violet|purple|fuchsia|pink|rose';
const UTILITY =
  'text|bg|border(?:-[xytrblse])?|ring(?:-offset)?|inset-ring|outline|divide|fill|stroke|from|via|to|shadow|inset-shadow|drop-shadow|decoration|accent|caret|placeholder';

const RAW_CLASS = new RegExp(
  `(?:^|[\\s:!])(?:${UTILITY})-(?:(?:${PALETTE})-\\d{2,3}|black|white)(?![\\w-])`,
);
const ARBITRARY = new RegExp(
  `(?:^|[\\s:!])(?:${UTILITY})-\\[(?:color:)?(?:#|rgb|hsl|hwb|lab|lch|oklab|oklch|color\\()`,
  'i',
);
const HEX = /^#(?:[0-9a-f]{3,4}|[0-9a-f]{6}|[0-9a-f]{8})$/i;

function rawColor(text) {
  const match = RAW_CLASS.exec(text) ?? ARBITRARY.exec(text) ?? HEX.exec(text.trim());
  return match ? match[0].trim().replace(/^[:!]/, '') : null;
}

export default {
  meta: {
    type: 'problem',
    docs: { description: 'Use the color roles from STYLE_GUIDE.md instead of raw colors.' },
    messages: {
      raw: 'Raw color "{{color}}". Use a color role such as text-ink, text-muted or bg-surface (see STYLE_GUIDE.md).',
    },
    schema: [],
  },
  create(context) {
    function check(node, text) {
      const color = rawColor(text);
      if (color) context.report({ node, messageId: 'raw', data: { color } });
    }
    return {
      Literal(node) {
        if (typeof node.value === 'string') check(node, node.value);
      },
      TemplateElement(node) {
        check(node, node.value.cooked ?? node.value.raw);
      },
    };
  },
};
