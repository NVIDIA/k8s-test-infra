# tilt-extensions

The Tilt extensions Mokka's Tiltfiles load with `ext://`, copied unmodified
from [tilt-dev/tilt-extensions](https://github.com/tilt-dev/tilt-extensions)
at commit `e72f135bc8aed2bb3d63f227f5508e6deb4560a9` (2026-11-18). They are
under the Apache License 2.0 in `LICENSE`.

The root `Tiltfile` points Tilt's default extension repository here, so Tilt
never clones tilt-extensions from GitHub. Each extension keeps only the files
it runs; tests and READMEs are left out.

To add an extension or move to a newer commit, copy the same files from a
checkout of that commit and update the commit above:

```bash
git clone https://github.com/tilt-dev/tilt-extensions /tmp/tilt-extensions
git -C /tmp/tilt-extensions checkout <commit>
cp /tmp/tilt-extensions/helm_resource/{Tiltfile,*-helper.py,namespacing.py,readback.py} third_party/tilt-extensions/helm_resource/
cp /tmp/tilt-extensions/k8s_attach/Tiltfile third_party/tilt-extensions/k8s_attach/
```
