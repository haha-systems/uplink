# Uplink v0.1.0 public beta release

The release maintainer approves the licence and public distribution. The release build workflow prepares candidate files and uploads them to the Actions run with read-only repository permissions. Public publication is a separate maintainer step.

## Build a candidate

Run the checks from the exact commit intended for release:

```sh
go mod verify
make ci-tools
make check GOLANGCI_LINT=./bin/tools/golangci-lint
make vuln
make fuzz FUZZ_TIME=30s
make release
(cd dist && shasum -a 256 -c SHA256SUMS)
```

The checkout must have the Go toolchain specified in `go.mod`. The package step uses Bash, tar, and a SHA-256 utility. It builds with CGO disabled. It also builds the pinned CycloneDX tool locally and derives an SBOM from each executable, including its Go standard library version.

The Actions workflow also runs on version tags and by manual dispatch. On a tag, the tag must match `uplink version`. For a local build targeting another GitHub repository, set `UPLINK_RELEASE_REPO=OWNER/REPO` before packaging. The workflow uses the current GitHub repository automatically.

| Candidate output | Contents |
| --- | --- |
| `uplink_0.1.0_{darwin,linux}_{arm64,amd64}.tar.gz` | Executable, documentation, and examples |
| `uplink_0.1.0_{darwin,linux}_{arm64,amd64}.cdx.json` | CycloneDX SBOM from the matching executable |
| `SHA256SUMS` | Checksums for the archives, SBOMs, and formula |
| `Formula/uplink.rb` | Homebrew formula with the candidate archive URLs and checksums |

The script builds all files in a temporary directory first. Use the files from a single candidate run. If an archive changes, regenerate the checksum manifest and formula from that build. The Homebrew template is in [packaging/uplink.rb.in](packaging/uplink.rb.in). The release workflow generates the final formula from the actual archives. Make it available in the maintainer-approved tap under `Formula/uplink.rb` once the corresponding GitHub assets are available.

## Release checklist

### Security acceptance

- [ ] CI is green on macOS and Linux, on ARM64 and AMD64. Formatting, lint, race-enabled tests, vet, and build all pass.
- [ ] All fuzz targets complete the release run. Review failures and retain regression inputs for fixes.
- [ ] `govulncheck` has no unresolved findings for production packages or linked symbols. Record the database date and any maintainer-approved exceptions with the affected versions and rationale. Package and binary scans do not prove call-path reachability or absence of vulnerabilities. The pinned scanner cannot type-check the Go 1.27 standard library in source call-graph mode.
- [ ] A fresh `init` authorises zero projects. Configuration permissions and sensitive-root checks pass. Traversal, symlink and hard-link rejection, exclusions, and reload revocation pass.
- [ ] HTTP rejects non-loopback listeners and invalid Host and Origin headers. When authentication is enabled, it rejects missing or incorrect credentials. Stdio and authenticated HTTP smoke tests pass. Audit logging fails closed and contains no credentials.
- [ ] Git inspection stays read-only. Unreachable commits stay disabled by default. Malformed Git metadata, resource limits, and response limits pass regression tests.
- [ ] Private vulnerability reporting is enabled and someone monitors reports. Verify the reporting link from a reporter account. [GitHub configuration instructions](https://docs.github.com/en/code-security/how-tos/report-and-fix-vulnerabilities/configure-vulnerability-reporting/configure-for-a-repository)

### Distribution acceptance

- [ ] The maintainer has selected and approved the project licence and reviewed third-party notice obligations. Include the approved files in the archive and review the generated SBOMs against the shipped binaries.
- [ ] Approve the exact version and commit for the public beta. Review the four archives for expected files and architectures. Verify every entry in `SHA256SUMS`.
- [ ] Extract and run `uplink version`, `uplink init`, `uplink doctor`, and a read-only MCP smoke test on each target. Verify the macOS minimum-version declaration and Linux kernel requirement.
- [ ] Verify Homebrew installation from the approved tap against the exact candidate archives. Check the URLs, platform selection, checksums, installation, and `brew test`. Test a hosted ChatGPT connection if the release notes claim that it works.
- [ ] After explicit maintainer approval, publish the approved archives, SBOMs, and checksum manifest for the `v0.1.0` prerelease. Add the matching formula to the approved tap. Verify downloads, checksums, and reporting links from a clean machine.
