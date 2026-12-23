# CBSE testing

All shared test infrastructure is kept below this directory.

- `e2e/`: digest-pinned Kubernetes smoke suite, manifests, and Go assertions.
- `harness/`: cluster preflight, image publishing, locking, diagnostics, cleanup, and harness self-tests.
- `mocks/`: source and Dockerfiles for the EDS and translator test doubles.

Component-local Go tests remain with their components (`experiment-operator/` and `scenario-manager/`), which keeps normal Go package tests discoverable. Use the repository-root commands rather than invoking harness scripts directly:

```bash
make test-fast
make test-smoke KUBECONFIG=/path/to/config CBSE_REGISTRY=<your-registry> CBSE_EXPECTED_APISERVER=<your-apiserver> CBSE_RUNNER_REPOSITORY=<your-runner-repository>
```

For a human-facing architecture overview and a guide to interpreting smoke artifacts, see [`docs/CBSE_TESTING_GUIDE.md`](../docs/CBSE_TESTING_GUIDE.md).
