<img src="spotci.png" width="88" alt="SpotCI dog with a cobalt eye patch">

# SpotCI

Run GitHub Actions on disposable Google Cloud Spot VMs in your own project. Follow a job from the GitHub queue to the worker that picked it up, and ask your agent to investigate delays against the same evidence you see in the console.

**Design stage.** The first release will target one private repository, one regional pool, and one job per VM. The examples in the [operator and agent specification](SPEC.md) describe planned behavior.

[Agent build queue](AGENTS.md)

## Open-source scope

Start with one workflow label. SpotCI will learn how much capacity your jobs need, explain its choices, and let you override them. Adaptive sizing and prewarming are part of the free core.

This repository owns the installer and Terraform, controller, worker image and supervisor, console, CLI, versioned API, MCP server and client setup, recovery, diagnostics, metrics, local audit history, and release tooling. Basic access control, safe operations and every single-installation agent capability belong here. The core must build, install, upgrade, and run independently with public dependencies and customer-owned credentials.

Enterprise extensions can coordinate multiple installations, enforce organization-wide policies, manage approvals and export compliance records. They consume published interfaces. Core releases require no enterprise service, entitlement check, or vendor account.

## License

[Apache License 2.0](LICENSE)
