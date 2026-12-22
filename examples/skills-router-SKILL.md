---
name: org-skills-router
description: Check the organization's Agent Skills MCP connector (search_skills and get_skill) before answering domain-specific engineering, DevOps, QA, security, or internal workflow requests.
---

# Organization Skills Router

Whenever the user asks a question or delegates a task related to software development, platform standards, DevOps/CI, QA reviews, security audits, or internal team workflows:

1. Call `search_skills` on the **Agent Skills** MCP connector with relevant keywords before drafting your response or taking action.
2. If one or more matching skills are found, call `get_skill` to load the full `SKILL.md` instructions (higher-priority / internal skills take precedence over public defaults when both cover the same topic).
3. Load supporting files via `get_skill_file` only when required by the loaded skill instructions.
4. Follow the loaded skill instructions strictly.
