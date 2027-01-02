# Repository Agent Charter

- Read [MAINTENANCE.md](MAINTENANCE.md) for product requirements, century-scale maintenance principles, and authority boundaries.
- Treat executable code and structured manifests in `architecture/` as the sole concrete context; do not rely on or author prose explanations of implementation details.
- Never write comments in source code, scripts, templates, or workflows; only language-mandated compiler or loader directives are allowed.
- Never copy concrete flags, paths, addresses, ports, exit codes, symbols, or version numbers into repository prose documentation.
- Codify every bug fix, convention, security boundary, and architectural assumption as an automated test before considering work complete.
- Keep zero external runtime or verification dependencies and verify all changes through the standard Go test suite.
- Use the repository [deslopify skill](.agents/skills/deslopify/SKILL.md) to survey subsystems for simplifications or implement maintainer-selected findings; during ordinary feature, fix, and test work, apply a brief self-cleanup pass before committing so defensive glue, premature helpers, and brittle tests do not accumulate.
