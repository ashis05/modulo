#!/usr/bin/env python3
"""Generate the README header SVGs (desktop and mobile) in the panel's own look.

Run from the repo root:  python3 docs/readme/make_svg.py
Colours are the panel tokens (panel/src/web/styles/tokens.css). The wordmark is
design/brand/modulo/final/wordmark.svg (paths only, so no font is needed).
Text uses system font stacks, because GitHub does not load web fonts in <img>.
"""
import re, pathlib

root = pathlib.Path(__file__).resolve().parents[2]
wm = (root / "design/brand/modulo/final/wordmark.svg").read_text()
WM_INNER = re.search(r"<svg[^>]*>(.*)</svg>\s*$", wm, re.S).group(1)
WM_INNER = re.sub(r"<title>.*?</title>", "", WM_INNER)

BG0, BG1, BG2 = "#0b0c0e", "#141517", "#1e1f21"
FG1, FG2, FG3 = "#f1f4f6", "#c4c8cb", "#9ea2a6"
LINE, LINE2 = "#2a2c2e", "#45484b"
ACCENT, CUT = "#62aaff", "#ff5b3a"
OK, WARN = "#5fd3a8", "#f0c05a"
UI = "ui-sans-serif, system-ui, -apple-system, 'Segoe UI', Helvetica, Arial, sans-serif"
MONO = "ui-monospace, 'SF Mono', Menlo, Consolas, 'DejaVu Sans Mono', monospace"

ARIA = ("Modulo. A self-hosted deploy platform you can safely share: secure by default, no open ports. "
        "Push to GitHub, Modulo builds the image, runs it as a hardened container and routes it at "
        "app-name-app.example.com, with logs, metrics, databases and backups in one panel.")


def t(x, y, s, size, fill=FG1, family=UI, weight=400, anchor="start", ls=0):
    s = s.replace("&", "&amp;")
    return (f'<text x="{x}" y="{y}" font-family="{family}" font-size="{size}" font-weight="{weight}" '
            f'fill="{fill}" text-anchor="{anchor}" letter-spacing="{ls}">{s}</text>')


def card(x, y, w, h, r=6, fill=BG1, stroke=LINE):
    return f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="{r}" fill="{fill}" stroke="{stroke}"/>'


def icon(kind, cx, cy, c):
    """Small 20px line icons, drawn by hand."""
    a = f'fill="none" stroke="{c}" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"'
    if kind == "git":
        return (f'<g transform="translate({cx-10} {cy-10})" {a}><circle cx="5" cy="4" r="2"/><circle cx="5" cy="16" r="2"/>'
                f'<circle cx="15" cy="9" r="2"/><path d="M5 6v8M15 11c0 3-4 3-8.5 4.5"/></g>')
    if kind == "build":
        return (f'<g transform="translate({cx-10} {cy-10})" {a}><path d="M3 6l7-3 7 3-7 3z"/>'
                f'<path d="M3 10l7 3 7-3M3 14l7 3 7-3"/></g>')
    if kind == "shield":
        return (f'<g transform="translate({cx-10} {cy-10})" {a}><path d="M10 2l7 3v5c0 4-3 7-7 8-4-1-7-4-7-8V5z"/>'
                f'<path d="M7 10l2 2 4-4"/></g>')
    return (f'<g transform="translate({cx-10} {cy-10})" {a}><circle cx="10" cy="10" r="7.5"/>'
            f'<path d="M2.5 10h15M10 2.5c3 3 3 12 0 15M10 2.5c-3 3-3 12 0 15"/></g>')


def stage(x, y, w, h, kind, title, sub, hot=False, small=False):
    ts, ss = (13, 11) if small else (15, 12)
    o = [card(x, y, w, h, 6, BG1, ACCENT if hot else LINE)]
    o.append(f'<rect x="{x+14}" y="{y+14}" width="32" height="32" rx="8" fill="{BG2}"/>')
    o.append(icon(kind, x + 30, y + 30, ACCENT if hot else FG2))
    o.append(t(x + 58, y + 27, title, ts, FG1, UI, 600))
    o.append(t(x + 58, y + 44, sub, ss, FG3, MONO))
    return "".join(o)


def arrow(x1, y1, x2, y2):
    return (f'<path d="M{x1} {y1}H{x2-6}" stroke="{LINE2}" stroke-width="1.5" stroke-dasharray="4 4"/>'
            f'<path d="M{x2-9} {y2-4}L{x2-3} {y2}L{x2-9} {y2+4}" fill="none" stroke="{LINE2}" stroke-width="1.5" '
            f'stroke-linecap="round" stroke-linejoin="round"/>')


def pill(x, y, label, color):
    w = 30 + len(label) * 6.9
    return (f'<rect x="{x}" y="{y}" width="{w:.0f}" height="20" rx="10" fill="{color}" fill-opacity="0.14"/>'
            f'<circle cx="{x+10}" cy="{y+10}" r="3" fill="{color}"/>'
            + t(x + 19, y + 14, label, 11, color, MONO, 500)), w


def rows(x, y, w, data, compact=False):
    """A deployments table in the panel's style."""
    rh = 36
    o = [card(x, y, w, rh * (len(data) + 1), 6)]
    o.append(f'<rect x="{x+1}" y="{y+1}" width="{w-2}" height="{rh-1}" rx="5" fill="{BG2}"/>')
    heads = ["COMMIT", "STATUS", "TRIGGER", "AGE"] if not compact else ["COMMIT", "STATUS", "AGE"]
    cols = [24, 150, 290, w - 80] if not compact else [16, 110, w - 60]
    for h, cx in zip(heads, cols):
        o.append(t(x + cx, y + 23, h, 10.5, FG3, MONO, 500, ls=0.9))
    for i, (sha, st, col, trig, age) in enumerate(data):
        ry = y + rh * (i + 1)
        o.append(f'<path d="M{x+1} {ry}H{x+w-1}" stroke="{LINE}"/>')
        o.append(t(x + cols[0], ry + 23, sha, 12.5, FG1, MONO))
        p, _ = pill(x + cols[1], ry + 8, st, col)
        o.append(p)
        if not compact:
            o.append(t(x + cols[2], ry + 23, trig, 12.5, FG2, UI))
        o.append(t(x + cols[-1], ry + 23, age, 12.5, FG3, MONO))
    return "".join(o)


DATA = [("a41f9c2", "live", OK, "push to main", "2m"),
        ("7be03d1", "building", WARN, "push to main", "now"),
        ("19c8e57", "replaced", FG3, "rollback target", "3d")]


def wordmark(x, y, h):
    w = h * 3611.8 / 840
    return (f'<svg x="{x}" y="{y}" width="{w:.1f}" height="{h}" viewBox="40 -780 3611.8 840" color="{FG1}" fill="none">'
            f'{WM_INNER}</svg>'), w


def desktop():
    W, H = 1280, 600
    o = [f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {W} {H}" role="img" aria-label="{ARIA}">',
         f'<rect width="{W}" height="{H}" rx="14" fill="{BG0}"/>',
         f'<rect x="0.5" y="0.5" width="{W-1}" height="{H-1}" rx="13.5" fill="none" stroke="{LINE}"/>']
    wmk, w = wordmark(64, 52, 64)
    o.append(wmk)
    o.append(t(66, 170, "The self-hosted platform you can safely share.", 30, FG1, UI, 600, ls=-0.6))
    o.append(t(66, 202, "Push to GitHub. Get a hardened container, a hostname, logs and backups. No open ports.", 16, FG3, UI))
    # status chips top right
    cx = W - 64
    for lab in ["GO AGENT", "REACT PANEL", "POSTGRES", "TRAEFIK", "CLOUDFLARED"][::-1]:
        cw = 24 + len(lab) * 7.4
        cx -= cw
        o.append(f'<rect x="{cx:.0f}" y="64" width="{cw:.0f}" height="26" rx="13" fill="{BG1}" stroke="{LINE}"/>')
        o.append(t(cx + cw / 2, 81.5, lab, 10.5, FG2, MONO, 500, "middle", 0.9))
        cx -= 8
    # pipeline
    sy, sh, sw, gap = 250, 60, 246, 56
    sx = 64
    items = [("git", "git push", "main branch"), ("build", "build", "Dockerfile or Railpack"),
             ("shield", "hardened container", "non-root, cap-drop ALL"), ("globe", "route", "your-app-app.example.com")]
    for i, (k, ti, su) in enumerate(items):
        x = sx + i * (sw + gap)
        o.append(stage(x, sy, sw, sh, k, ti, su, hot=(i == 3)))
        if i < 3:
            o.append(arrow(x + sw + 8, sy + sh / 2, x + sw + gap - 8, sy + sh / 2))
    o.append(t(64, 350, "DEPLOYMENTS", 10.5, FG3, MONO, 500, ls=1.2))
    o.append(rows(64, 362, 760, DATA))
    # side card: security
    sx2 = 856
    o.append(card(sx2, 362, W - 64 - sx2, 144))
    o.append(t(sx2 + 20, 392, "NO PUBLISHED PORTS", 10.5, FG3, MONO, 500, ls=1.2))
    lines = [("browser", FG2), ("cloudflared tunnel", FG2), ("traefik", FG2), ("app container", ACCENT)]
    for i, (lab, c) in enumerate(lines):
        yy = 418 + i * 24
        o.append(f'<circle cx="{sx2+26}" cy="{yy-4}" r="4" fill="{c}"/>')
        if i < 3:
            o.append(f'<path d="M{sx2+26} {yy+1}V{yy+16}" stroke="{LINE2}" stroke-width="1.5"/>')
        o.append(t(sx2 + 42, yy, lab, 13, c, MONO))
    # brand cut accent
    o.append(f'<path d="M{W-64-40} {H-34}L{W-64} {H-48}" stroke="{CUT}" stroke-width="4" stroke-linecap="round"/>')
    o.append(t(64, 566, "example.com", 12, FG3, MONO))
    o.append("</svg>")
    return "\n".join(o)


def mobile():
    W, H = 600, 724
    o = [f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {W} {H}" role="img" aria-label="{ARIA}">',
         f'<rect width="{W}" height="{H}" rx="14" fill="{BG0}"/>',
         f'<rect x="0.5" y="0.5" width="{W-1}" height="{H-1}" rx="13.5" fill="none" stroke="{LINE}"/>']
    wmk, w = wordmark(32, 36, 44)
    o.append(wmk)
    o.append(t(33, 128, "The self-hosted platform", 24, FG1, UI, 600, ls=-0.4))
    o.append(t(33, 158, "you can safely share.", 24, FG1, UI, 600, ls=-0.4))
    o.append(t(33, 188, "Push to GitHub. Get a hardened container,", 14, FG3, UI))
    o.append(t(33, 208, "a hostname, logs and backups. No open ports.", 14, FG3, UI))
    items = [("git", "git push", "main branch"), ("build", "build", "Dockerfile or Railpack"),
             ("shield", "hardened container", "non-root, cap-drop ALL"), ("globe", "route", "your-app-app.example.com")]
    sy, sh, step = 236, 60, 76
    sw = W - 64
    for i, (k, ti, su) in enumerate(items):
        o.append(stage(32, sy + i * step, sw, sh, k, ti, su, hot=(i == 3), small=True))
        if i < 3:
            yy = sy + i * step + sh
            o.append(f'<path d="M62 {yy+2}V{yy+14}" stroke="{LINE2}" stroke-width="1.5" stroke-dasharray="3 3"/>')
    o.append(t(33, 568, "DEPLOYMENTS", 10.5, FG3, MONO, 500, ls=1.2))
    o.append(rows(32, 578, sw, DATA[:2], compact=True))
    o.append("</svg>")
    return "\n".join(o)


(root / "docs/readme/modulo.svg").write_text(desktop())
(root / "docs/readme/modulo-mobile.svg").write_text(mobile())
print("ok")
