# Embedded EasyTier core source

The patches contain the Rust changes used by the mihomo Go host. Apply them to
the official EasyTier v2.7.2 commit
`2d5d1c9ee8538dbed4e3111f4f19e73a279a7d3c` in a separate checkout:

```powershell
$source = 'output/easytier/upstream-v2.7.2'
git clone -c core.autocrlf=false --branch v2.7.2 --depth 1 https://github.com/EasyTier/EasyTier.git $source
if ((git -C $source rev-parse HEAD) -ne '2d5d1c9ee8538dbed4e3111f4f19e73a279a7d3c') { throw 'Unexpected EasyTier revision' }
$patches = Get-ChildItem third_party/easytier-core-patches/*.patch | Sort-Object Name
foreach ($patch in $patches) {
    git -C $source am --whitespace=nowarn $patch.FullName
    if ($LASTEXITCODE -ne 0) { throw "Could not apply $($patch.Name)" }
}
```

The Go host fork lives in `third_party/easytier-go`. Its embedded artifact and
protobuf bindings are regenerated together from the clean patched checkout:

```powershell
$env:EASYTIER_SOURCE = (Resolve-Path $source).Path
Push-Location third_party/easytier-go
try { go generate ./... } finally { Pop-Location }
```

Generation requires project-local Rust 1.95 with `wasm32-wasip1`, a C compiler
and WASI sysroot for ring and KCP, protoc 35.1, protoc-gen-go 1.36.11, and
Binaryen 131. On Windows use Git's Bash and the GNU Rust toolchain. Configure
`CC_wasm32_wasip1`, `AR_wasm32_wasip1`, `WASI_SYSROOT`, `PROTOC`, `PROTOC_INCLUDE`, and
`WASM_OPT` to the isolated tool locations. The build script enables WG,
QUIC, KCP, proxy smoltcp, management RPC, host encryption, and host message
tunnels. No tool installation is performed by the Go consumer build.

With the isolated Windows tools already prepared for this workspace, run
`./tools/build-easytier-core.ps1` from the project root. That script runs the
same generator using the project-local toolchain and dependency cache.
For a cold cache use `cargo fetch --locked --target wasm32-wasip1` in the
patched checkout with the same toolchain and project-local `CARGO_HOME`
before the offline build. The Windows build uses the supplied protoc and
its include directory directly.

The second patch gives the WASI reactor a way to release empty TCP payload
buffers in TIME-WAIT. The build script checks the cached smoltcp 0.14.0
archive against the Cargo.lock checksum, extracts a private copy under
`target/` and applies the patch there. The registry stays untouched.
The two patches produce Git tree `c34c44ebcd6d8962f32d761b699fea8bd9c1c599`.

Vendored protocol libraries in the patch series retain their upstream
licenses. The WASI changes supply abstract sockets and registered timers;
the WireGuard, KCP, and QUIC algorithms remain in their upstream libraries.

`internal/artifact/provenance.go` identifies the exact source commit and
optimized WASM SHA-256. `proto/provenance.go` records the same source commit
and the management schema digest. Git `am` creates a new source commit when
applied elsewhere, so regeneration updates both provenance files to that
checkout's identity.
