# Modulo logo, final set

"Ensō cut": a tapered brush ring, the ensō, broken by one vermilion slash. The ring is the boundary; the slash is the cut that makes each app its own module. In the wordmark the ring is the last "o" of "modulo".

| File | Use |
|---|---|
| `mark.svg` | Mark for dark backgrounds, 24px and up |
| `mark-light.svg` | Same, for light backgrounds |
| `mark-mono.svg` | One colour via `currentColor` (ring and slash both) |
| `mark-16.svg` | Optical variant for 16 to 23px: thicker ring, shorter, simpler cut. Also the favicon (`panel/public/favicon.svg`) |
| `wordmark.svg` | Mark + "modulo" on dark backgrounds |
| `wordmark-light.svg` | For light backgrounds |

Everything is paths only, no font needed. The raster icons in `panel/public/` (`favicon-16.png`, `favicon-32.png`, `favicon.ico`, `apple-touch-icon.png` 180, `icon-512.png`) are rendered from these files; the two touch/app icons sit on a `#0b0c0e` rounded square.

## Colours

| Role | Dark background | Light background |
|---|---|---|
| Ring and letters (ink) | `#f1f4f6` | `#141517` |
| Slash (vermilion) | `#ff5b3a` | `#d4351c` |
| Background reference | `#0b0c0e` | `#ffffff` |

In the panel the slash is the `--brand-cut` token (`panel/src/web/styles/tokens.css`), separate from `--accent`; it never means a status.

## Contrast

- Ink `#f1f4f6` on `#0b0c0e`: 17.7:1.
- Vermilion `#ff5b3a` on `#0b0c0e`: 6.4:1.
- Ink `#141517` on white: 18.3:1.
- Vermilion `#d4351c` on white: 4.9:1 (4.5:1 on `#f6f7f8`). Both pass the 3:1 bar for graphics; use `#d4351c`, not `#ff5b3a`, on anything light.

## Rules

- Clear space: at least a quarter of the mark's width on every side.
- Minimum size: mark 16px (use `mark-16.svg` below 24px); lockup 80px wide.
- Use the mono file only when one colour is forced (print, embossing, tinted UI). Never recolour the slash in the colour versions.
- The favicon has no background, so its ring is light ink: fine on dark and neutral tab strips, weak on a pure white one.

## Don'ts

- Don't close the ring, make it a perfect circle, or flip, rotate or squash it.
- Don't move the slash or change its angle; it always runs bottom-left to top-right.
- Don't add outlines, glows, gradients or drop shadows.
- Don't retype the wordmark in a font.
- Don't put the dark-background files on light backgrounds, or the reverse.
- Don't stretch; scale proportionally only.
