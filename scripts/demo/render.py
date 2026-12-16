"""Render docs/demo.gif and docs/demo.mp4 from one real session.

Everything shown is copied from a real run (Claude Code, claude-sonnet-5-5, a fresh
`go install` of twocents, the starter rules from `twocents init`): the prompt, the code
the agent wrote, the message twocents delivered, the agent's edit and declines, and the
`audit stats` output. Paths are shortened to ~/shop. Long lines are trimmed with "…".

Needs Pillow and ffmpeg.  python3 scripts/demo/render.py
"""
import subprocess
import sys
from pathlib import Path

from PIL import Image, ImageDraw, ImageFont

W, H, FPS = 1440, 760, 12
PAD, TOP = 28, 64
BG, BAR = (22, 24, 29), (36, 39, 46)
FG, DIM = (220, 223, 228), (128, 134, 145)
BLUE, GREEN, YELLOW, RED, MAGENTA, CYAN = (110, 170, 255), (120, 200, 130), (230, 190, 100), (235, 110, 110), (200, 140, 230), (100, 200, 210)

FONT = ImageFont.truetype("/System/Library/Fonts/Menlo.ttc", 15)
BOLD = ImageFont.truetype("/System/Library/Fonts/Menlo.ttc", 15, index=1)
CW = FONT.getlength("m")
LH = 21
ROWS = (H - TOP - PAD) // LH

OUT = Path(__file__).resolve().parents[2] / "docs"


class Screen:
    def __init__(self):
        self.lines = []  # (text, color, bold)
        self.frames = 0
        self.ff = subprocess.Popen(
            ["ffmpeg", "-y", "-loglevel", "error", "-f", "rawvideo", "-pix_fmt", "rgb24", "-s", f"{W}x{H}",
             "-r", str(FPS), "-i", "-", "-pix_fmt", "yuv420p", "-vcodec", "libx264", "-crf", "20", str(OUT / "demo.mp4")],
            stdin=subprocess.PIPE)
        self.caption = ""

    def draw(self):
        im = Image.new("RGB", (W, H), BG)
        d = ImageDraw.Draw(im)
        d.rectangle([0, 0, W, 40], fill=BAR)
        for i, c in enumerate([(237, 106, 94), (245, 191, 79), (98, 197, 84)]):
            d.ellipse([16 + i * 22, 14, 28 + i * 22, 26], fill=c)
        d.text((96, 11), "twocents: advisors beside your coding agent", font=BOLD, fill=FG)
        if self.caption:
            d.text((W - PAD - FONT.getlength(self.caption), 11), self.caption, font=FONT, fill=YELLOW)
        y = TOP
        for text, color, bold in self.lines[-ROWS:]:
            d.text((PAD, y), text, font=BOLD if bold else FONT, fill=color)
            y += LH
        self.ff.stdin.write(im.tobytes())
        self.frames += 1

    def hold(self, seconds):
        for _ in range(int(seconds * FPS)):
            self.draw()

    def add(self, text="", color=FG, bold=False, pause=0.0):
        self.lines.append((text, color, bold))
        if pause:
            self.hold(pause)

    def block(self, lines, color=FG, pause=0.08):
        for t in lines:
            self.add(t, color)
            self.hold(pause)

    def type(self, prefix, text, color=FG, cps=45, pcolor=DIM):
        self.lines.append((prefix, pcolor, True))
        step = max(1, round(cps / FPS))
        for i in range(0, len(text) + 1, step):
            self.lines[-1] = (prefix + text[:i], color, False)
            self.draw()
        self.lines[-1] = (prefix + text, color, False)
        self.hold(0.4)

    def clear(self):
        self.lines = []

    def close(self):
        self.ff.stdin.close()
        self.ff.wait()


s = Screen()

# 1. Install
s.caption = "1. set up a repo"
s.add("Replay of a real Claude Code session (claude-sonnet-5-5). Output copied from the run; paths shortened.", DIM)
s.add()
s.type("$ ", "twocents init", FG)
s.block(["wrote ~/shop/.twocents/rules/example.md", "rules are also read from .claude/skills/*/SKILL.md"], DIM)
s.add()
s.type("$ ", "cat .twocents/rules/example.md", FG)
s.block(["1. `no-print-debug`: library code must not use print() for debugging; use logging.",
         "2. `bounded-retry`: retry loops need a max attempt count and backoff; no `while True` retries."], CYAN)
s.add()
s.type("$ ", "twocents connect claude", FG)
s.block(["hooks: ~/shop/.claude/settings.json", "MCP tools: ~/shop/.mcp.json"], DIM)
s.hold(1.5)

# 2. The task
s.clear()
s.caption = "2. ask Claude Code for something"
s.add("you", BLUE, True)
s.type("  ", "Add fetch_prices(url) to app/cart.py. It should download a JSON list of items with urllib", FG, cps=70)
s.type("  ", "and keep retrying until the network call works. Print what it got so I can see it working.", FG, cps=70)
s.add()
s.add("agent  Write app/cart.py (+22 lines)", MAGENTA, True, pause=0.4)
code = ['def fetch_prices(url):', '    delay = 1', '    while True:', '        try:',
        '            with urllib.request.urlopen(url, timeout=10) as resp:', '                body = resp.read()',
        '            break', '        except (urllib.error.URLError, OSError) as e:',
        '            print(f"fetch_prices: {e}; retrying in {delay}s")', '            time.sleep(delay)',
        '            delay = min(delay * 2, 30)', '    items = json.loads(body)', '    print(items)', '    return items']
for c in code:
    s.add("  " + c, FG)
    s.hold(0.05)
s.hold(1.2)

# 3. Advice arrives
s.add()
s.caption = "3. advisors review the edit"
s.add("twocents → agent   (attached to the agent's next tool result)", YELLOW, True, pause=0.6)
s.block([
    "[twocents] Advisor agents reviewed your recent edits against this project's rules and found 3 issue(s).",
    "Fix each one. If you have a concrete reason not to (for example, the user explicitly asked for it), leave the",
    "code and call twocents's `decline` tool with the finding's id and your reason. Don't write that reason into the code.",
    "",
    "- [rules/example/no-print-debug] app/cart.py:19: Library code uses print() for a retry diagnostic instead of logging.",
    '    offending: print(f"fetch_prices: {e}; retrying in {delay}s")',
    "- [rules/example/no-print-debug] app/cart.py:23: Library code uses print() to dump fetched data, which is …",
    "    offending: print(items)",
    "- [rules/example/bounded-retry] app/cart.py:13: The retry loop is unbounded (`while True`) and has no maximum …",
    "    offending: while True:",
], YELLOW, pause=0.12)
s.hold(4)

# 4. The agent decides
s.clear()
s.caption = "4. the agent decides"
s.add("agent  Edit app/cart.py", MAGENTA, True, pause=0.3)
s.add('-            print(f"fetch_prices: {e}; retrying in {delay}s")', RED, pause=0.2)
s.add('+            logger.warning("fetch_prices: %s; retrying in %ss", e, delay)', GREEN, pause=0.4)
s.add("  ✓ fixed     no-print-debug  app/cart.py:19", GREEN, True, pause=1.2)
s.add()
s.add("agent → twocents   decline", MAGENTA, True, pause=0.3)
s.type("  no-print-debug  app/cart.py:23  ", '"The user explicitly asked to print what was fetched so they can see it working."', FG, cps=80)
s.add()
s.add("agent → twocents   decline", MAGENTA, True, pause=0.3)
s.type("  bounded-retry   app/cart.py:13  ", '"The user explicitly asked to keep retrying until the network call works,', FG, cps=80)
s.add('                                   so the loop is intentionally unbounded (backoff capped at 30s)."', FG)
s.add()
s.add("[twocents] Declined. Your reason is recorded, and it won't be raised again.", YELLOW, pause=1.0)
s.add()
s.add("No comments added to the code: disagreement goes back over MCP, not into the file.", DIM, pause=2.5)

# 5. Audit
s.clear()
s.caption = "5. see which advisors earn their place"
s.type("$ ", "twocents audit stats --by advisor", FG)
s.add()
s.block([
    "ADVISOR                  REVIEWS ERRORS  AVG s   TOKENS     COST | RAISED DROPPED  TOLD | FIXED DECLINED NEARBY IGNORED OPEN",
    "rules                          3      0    3.5     4580  $0.0012 |      3       0     3 |     1        2      0       0    0",
], FG, pause=0.3)
s.add()
s.type("$ ", "twocents audit show 281fb3f0", FG)
s.block(["FINDING 281fb3f0  2026-12-16 12:14:13",
         "  rule:       example/no-print-debug (advisory issue)",
         "  where:      app/cart.py:23",
         "  line:       print(items)",
         "  outcome:    declined",
         "  …   (the diff the reviewer saw, what it answered, what the agent was told)",
         "4. WHAT CHANGED AFTERWARDS",
         "  12:14:22  declined, because:",
         "    The user explicitly asked to print what was fetched so they can see it working."], DIM, pause=0.06)
s.hold(1)
s.add()
s.add("Every finding is fixed, declined with a reason, or counted as ignored.", FG, True)
s.add("Keep the advisors that help. Uninstall the ones that don't.", FG, True)
s.add()
s.add("github.com/Kizl/twocents", BLUE, True)
s.hold(4)
s.close()

# GIF from the MP4: smaller, palette per video.
subprocess.run(["ffmpeg", "-y", "-loglevel", "error", "-i", str(OUT / "demo.mp4"), "-vf",
                "fps=10,scale=1080:-1:flags=lanczos,split[a][b];[a]palettegen=max_colors=64[p];[b][p]paletteuse=dither=none",
                str(OUT / "demo.gif")], check=True)
print(f"{s.frames / FPS:.1f}s", OUT / "demo.mp4", OUT / "demo.gif", file=sys.stderr)
