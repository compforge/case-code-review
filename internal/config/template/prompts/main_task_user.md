<review_task>
Investigate the changed behavior across all paths in this Unit. Follow the supplied links to check contracts between callers and implementations. Links guide investigation and need verification against the diff. Anchor each claim in a changed line of a listed target. Use the attached file messages and knowledge before fetching more context. Submit each mature Hypothesis as soon as it is ready so independent review can begin, then continue with the next material lead. Finish naturally when no lead remains.
</review_task>

<unit_paths>
{{unit_paths}}
</unit_paths>

<unit_diff>
{{diff}}
</unit_diff>

{{unit_materials}}
Use the visible file inventory to avoid redundant reads. Outlines and references are navigation hints. Fetch missing bodies with read_files. Other changed files and component manifests are context only. Check usage sites for affected callers and verify links against source.

Current time in the real world: {{current_system_date_time}}

<user_task>
### Requirement Background (Optional)
{{requirement_background}}

### Authored Intent
- `spec`: intended guarantees.
- `case`: expected/forbidden outcomes, not proof of a passing test.
- `rule`: relevant review constraints.
- `why`: design rationale.
- `ideal`: target design, not a current requirement.
- `tmp`: temporary measure; check any relevant `until` condition, without assuming removal is due.
- `link`: references to read only when needed.
Distinguish intended behavior from actual behavior; verify conflicting claims in comments or test descriptions against the relevant execution path.

### Review Plan (Optional)
{{plan_guidance}}

</user_task>
