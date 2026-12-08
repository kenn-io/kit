# MCP skills invariants

- Serve only the ordered authored guides supplied to `New`; never read runtime
  skill directories, accept paths, or execute guides.
- Kit writes frontmatter, and the manifest digest covers the exact bytes served.
- Validate skill names and descriptions through the SDK's `VerifySkillMD`;
  do not add a fallback tool.
- Authentication, authorization and transport belong to the application.
