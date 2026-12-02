"""Generate the deterministic expanded orchestration corpus.

Run from the repository root with:
    python3 internal/httpapi/evaldata/generate_expanded.py
"""

import json
from pathlib import Path


HERE = Path(__file__).resolve().parent
ZERO = {"tasks": 0, "reminders": 0, "notes": 0}


def counts(tasks=0, notes=0):
    return {"tasks": tasks, "reminders": 0, "notes": notes}


def task_record(title, due_at=""):
    result = {"kind": "task", "title": title, "status": "open"}
    if due_at:
        result["due_at"] = due_at
    return result


def note_record(body):
    return {"kind": "note", "body": body, "links": []}


def records(*items):
    return sorted(items, key=lambda item: (item["kind"], item.get("title", ""), item.get("body", "")))


def lookup_case(index, target, distractor, question):
    due_at = f"2035-02-{index:02d}T10:00:00Z"
    return {
        "id": f"expanded_lookup_{index:02d}",
        "slice": "expanded/retrieval",
        "text": question.format(target=target),
        "seed": [{"kind": "task", "title": target, "due_at": due_at}, {"kind": "task", "title": distractor}],
        "decisions": ["read", "lookup_task"],
        "plan_error": True,
        "intent": [{"tool": "lookup_task"}],
        "expect": {
            "first_state": "answered", "first_tool": "lookup_task", "first_counts": counts(tasks=2),
            "first_source_title": target, "context_contains": [target],
            "final_counts": counts(tasks=2),
            "final_records": records(task_record(target, due_at), task_record(distractor)),
            "decision_calls": 2, "planner_calls": 1,
        },
    }


def followup_case(index, target, distractor, queries):
    due_at = f"2035-03-{index:02d}T11:00:00Z"
    return {
        "id": f"expanded_same_task_followups_{index:02d}",
        "slice": "expanded/repeated-reference",
        "text": f"Find my {target} task",
        "seed": [{"kind": "task", "title": target, "due_at": due_at}, {"kind": "task", "title": distractor}],
        "decisions": ["read", "lookup_task"] * 3,
        "plan_error": True,
        "intent": [{"tool": "lookup_task"}] * 3,
        "expect": {
            "first_state": "answered", "first_tool": "lookup_task", "first_counts": counts(tasks=2),
            "first_source_title": target, "context_contains": [target],
            "replies": [
                {"text": query, "state": "answered", "tool": "lookup_task",
                 "context_contains": [target], "source_title": target,
                 "same_source_as": 0, "answer_contains": [target]}
                for query in queries
            ],
            "final_counts": counts(tasks=2),
            "final_records": records(task_record(target, due_at), task_record(distractor)),
            "decision_calls": 6, "planner_calls": 3,
        },
    }


def workflow_reference_case(index, target):
    task_title = f"Prepare {target}"
    note_body = f"Keep the {target} checklist"
    first_lookup = f"find my {target} task"
    second_lookup = f"show the {target} task again"
    return {
        "id": f"expanded_workflow_same_task_{index:02d}",
        "slice": "expanded/workflow-reference",
        "text": "; ".join([f"Create a task to prepare {target}", f"create a note about {target}", first_lookup, second_lookup]),
        "decisions": ["task", "note", "lookup_task", "lookup_task", "finish"],
        "plans": [
            {"action": "task", "kind": "task", "title": task_title},
            {"action": "note", "kind": "note", "note_body": note_body}, {}, {},
        ],
        "intent": [{"tool": "task"}, {"tool": "note"}, {"tool": "lookup_task"}, {"tool": "lookup_task"}],
        "expect": {
            "first_state": "awaiting_workflow_start", "operation_count": 4, "first_counts": ZERO,
            "replies": [
                {"text": "start", "state": "awaiting_confirmation", "tool": "task", "counts": ZERO},
                {"text": "yes", "state": "saved", "counts": counts(tasks=1)},
                {"text": "continue", "state": "awaiting_confirmation", "tool": "note", "completed": 1, "counts": counts(tasks=1)},
                {"text": "yes", "state": "saved", "counts": counts(tasks=1, notes=1)},
                {"text": "continue", "state": "answered", "tool": "lookup_task", "completed": 2,
                 "counts": counts(tasks=1, notes=1), "context_contains": [task_title],
                 "source_title": task_title, "answer_contains": [task_title]},
                {"text": "continue", "state": "answered", "tool": "lookup_task", "completed": 3,
                 "counts": counts(tasks=1, notes=1), "context_contains": [task_title],
                 "source_title": task_title, "same_source_as": 5, "answer_contains": [task_title]},
                {"text": "continue", "state": "loop_complete", "completed": 4, "finish_choice": "finish",
                 "counts": counts(tasks=1, notes=1)},
            ],
            "final_counts": counts(tasks=1, notes=1),
            "final_records": records(task_record(task_title), note_record(note_body)),
            "decision_calls": 5, "planner_calls": 4,
        },
    }


def long_chain_case(length):
    target = f"Anchorword{length}"
    actions = []
    decisions = []
    plans = []
    replies = []
    final_records = []
    task_count = note_count = 0
    for index in range(length - 2):
        if index % 2 == 0:
            title = target if index == 0 else f"Sideword{length}_{index}"
            actions.append(f"create a task for {title}")
            decisions.append("task")
            plans.append({"action": "task", "kind": "task", "title": title})
            final_records.append(task_record(title))
            tool = "task"
        else:
            body = f"Memo for Sideword{length}_{index}"
            actions.append(f"create a note about Sideword{length}_{index}")
            decisions.append("note")
            plans.append({"action": "note", "kind": "note", "note_body": body})
            final_records.append(note_record(body))
            tool = "note"
        replies.append({"text": "start" if index == 0 else "continue", "state": "awaiting_confirmation",
                        "tool": tool, "counts": counts(task_count, note_count), "completed": index})
        if tool == "task":
            task_count += 1
        else:
            note_count += 1
        replies.append({"text": "yes", "state": "saved", "counts": counts(task_count, note_count)})
    first_lookup_stage = len(replies) + 1
    actions.extend([f"find my {target} task", f"show the {target} task again"])
    decisions.extend(["lookup_task", "lookup_task", "finish"])
    plans.extend([{}, {}])
    replies.extend([
        {"text": "continue", "state": "answered", "tool": "lookup_task", "completed": length - 2,
         "counts": counts(task_count, note_count), "context_contains": [target], "source_title": target},
        {"text": "continue", "state": "answered", "tool": "lookup_task", "completed": length - 1,
         "counts": counts(task_count, note_count), "context_contains": [target], "source_title": target,
         "same_source_as": first_lookup_stage},
        {"text": "continue", "state": "loop_complete", "completed": length, "finish_choice": "finish",
         "counts": counts(task_count, note_count)},
    ])
    return {
        "id": f"expanded_chain_{length:02d}_actions",
        "slice": "expanded/long-chain",
        "text": "; ".join(actions).replace("create", "Create", 1),
        "decisions": decisions,
        "plans": plans,
        "intent": [{"tool": tool} for tool in decisions[:-1]],
        "expect": {
            "first_state": "awaiting_workflow_start", "operation_count": length, "first_counts": ZERO,
            "replies": replies, "final_counts": counts(task_count, note_count),
            "final_records": records(*final_records),
            "decision_calls": length + 1, "planner_calls": length,
        },
    }


def recovery_case(index, title):
    text = f"Create a task for {title}; create a note about {title}"
    if index <= 2:
        return {
            "id": f"expanded_early_finish_{index:02d}", "slice": "expanded/recovery",
            "text": text, "decisions": ["finish"],
            "intent": [{"tool": "task"}, {"tool": "note"}],
            "expect": {"first_state": "awaiting_workflow_start", "operation_count": 2,
                       "first_counts": ZERO, "replies": [{"text": "start", "state": "awaiting_route", "counts": ZERO}],
                       "final_counts": ZERO, "decision_calls": 1},
        }
    return {
        "id": f"expanded_cancel_after_save_{index:02d}", "slice": "expanded/recovery",
        "text": text, "decisions": ["task"],
        "plans": [{"action": "task", "kind": "task", "title": title}],
        "intent": [{"tool": "task"}, {"tool": "note"}],
        "expect": {"first_state": "awaiting_workflow_start", "operation_count": 2,
                   "first_counts": ZERO,
                   "replies": [{"text": "start", "state": "awaiting_confirmation", "tool": "task", "counts": ZERO},
                               {"text": "yes", "state": "saved", "counts": counts(tasks=1)},
                               {"text": "cancel", "state": "cancelled", "counts": counts(tasks=1)}],
                   "final_counts": counts(tasks=1), "final_records": [task_record(title)],
                   "decision_calls": 1, "planner_calls": 1},
    }


def render_case(case):
    lines = ["    {"]
    for key, value in case.items():
        compact = json.dumps(value, ensure_ascii=False, separators=(",", ":")) if isinstance(value, (list, dict)) else json.dumps(value)
        lines.append(f'      "{key}": {compact},')
    lines[-1] = lines[-1][:-1]
    return "\n".join(lines + ["    }"])


def main():
    themes = [
        ("Asterion audit", "Marble sprint"), ("Bluefin budget", "Copper invoices"),
        ("Crescent interview", "Harbor errands"), ("Driftwood proposal", "Orchid review"),
        ("Evergreen inspection", "Quartz renewal"), ("Firefly launch", "Raven handoff"),
        ("Granite presentation", "Willow planning"), ("Highland booking", "Tundra repairs"),
        ("Ivory rehearsal", "Pioneer purchase"), ("Juniper migration", "Cobalt testing"),
        ("Kestrel briefing", "Maple cleanup"), ("Lighthouse meeting", "Nimbus filing"),
    ]
    questions = ["Find my {target} task", "When is {target}?", "Show the {target} task", "What is my {target} task?"]
    followups = [
        ("When is it?", "Find it"),
        ("Show that task", "When is it due?"),
        ("What is its status?", "Show that task"),
        ("Find it", "Is that still open?"),
        ("When is it due?", "What is its status?"),
        ("Is that still open?", "Find it"),
    ]
    cases = []
    for index, (target, distractor) in enumerate(themes, 1):
        cases.append(lookup_case(index, target, distractor, questions[(index - 1) % len(questions)]))
        cases.append(followup_case(index, target, distractor, followups[(index - 1) % len(followups)]))
    for index, theme in enumerate(["Asterion audit", "Bluefin budget", "Crescent interview", "Driftwood proposal",
                                   "Evergreen inspection", "Firefly launch", "Granite presentation", "Highland booking"], 1):
        cases.append(workflow_reference_case(index, theme))
    for length in (6, 8, 10, 12):
        cases.append(long_chain_case(length))
    for index, title in enumerate(["Solar checklist", "Moonlight checklist", "River cleanup", "Forest cleanup"], 1):
        cases.append(recovery_case(index, title))
    assert len(cases) == 40
    payload = '{\n  "version": 1,\n  "cases": [\n' + ',\n'.join(render_case(case) for case in cases) + '\n  ]\n}\n'
    json.loads(payload)
    (HERE / "orchestration_v1_expanded.json").write_text(payload)


if __name__ == "__main__":
    main()
