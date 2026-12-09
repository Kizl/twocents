"""A machine-wide watcher: run it once, and every Claude Code session reports to it.

    python3 watcher.py --http 127.0.0.1:7600

~/.skill-issue/config.json:
    {"advisors": {"watcher": {"url": "http://127.0.0.1:7600/mcp", "share": ["prompt", "context"]}}}
"""
import os
import sys

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))
from skill_issue_advisor import Advice, Advisor  # noqa: E402

advisor = Advisor("watcher", events=["task_started", "file_changed", "context_shared", "consult"])
seen_projects: dict[str, int] = {}  # one process sees every repo and session


@advisor.review
def review(event):
    seen_projects[event.project] = seen_projects.get(event.project, 0) + 1
    if event.type == "file_changed":
        return [Advice.violation("no-todo", evidence=l.text, message="TODO left in new code",
                                 fix="resolve it, or open a ticket and reference it")
                for l in event.added if "TODO" in l.text]
    if event.type == "consult":
        return [Advice.answer("watcher", message=f"I've seen {len(seen_projects)} project(s) this run; "
                              f"this one has sent {seen_projects[event.project]} event(s). No objections.")]
    return []


if __name__ == "__main__":
    advisor.run()
