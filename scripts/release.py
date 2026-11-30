"""Build local release assets and images. Publishing is a separate, guarded command."""
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile

from tooling import ROOT, AGENT, go_binary, go_environment, run

ARCHITECTURES = ['amd64', 'arm64']
# The production images and their Dockerfiles; builds run from the repository root.
IMAGES = {
    'backend': 'docker/backend/Dockerfile',
    'proxy': 'docker/proxy/Dockerfile',
}
DEFAULT_REPOSITORY = 'wheakerd/veilpost'
DEPLOY = ROOT / 'deploy'

VERSION_PATTERN = re.compile(
    r'v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)'
    r'(?:-((?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)'
    r'(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?'
)
REPOSITORY_PATTERN = re.compile(r'[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+')
# A registry path in lowercase, such as ghcr.io/owner.
NAMESPACE_PATTERN = re.compile(r'[a-z0-9]+(?:[.-][a-z0-9]+)*(?::[0-9]+)?(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)+')
DIGEST_PATTERN = re.compile(r'sha256:[0-9a-f]{64}')
INDEX_TYPES = {'application/vnd.oci.image.index.v1+json', 'application/vnd.docker.distribution.manifest.list.v2+json'}

# Placeholders replaced in the released deployment files.
COMPOSE_IMAGE = '${{VPN_{name}_IMAGE:?released compose files pin the {lower} image by digest}}'
SCRIPT_SETTINGS = ('release_version', 'release_repository', 'bundle_sha256')


def version_input(value):
    if not VERSION_PATTERN.fullmatch(value):
        raise ValueError('VERSION must be vMAJOR.MINOR.PATCH, optionally with a SemVer prerelease suffix.')
    return value


def repository_input(value=None):
    value = value if value is not None else (os.environ.get('GITHUB_REPOSITORY') or DEFAULT_REPOSITORY)
    if not REPOSITORY_PATTERN.fullmatch(value):
        raise ValueError('GITHUB_REPOSITORY must be an explicit owner/repository.')
    return value


def image_namespace(repository):
    """Where the images are published: VPN_IMAGE_NAMESPACE or ghcr.io/<owner>."""
    value = os.environ.get('VPN_IMAGE_NAMESPACE') or 'ghcr.io/' + repository.split('/')[0].lower()
    if not NAMESPACE_PATTERN.fullmatch(value):
        raise ValueError('VPN_IMAGE_NAMESPACE must be a lowercase registry path such as ghcr.io/owner.')
    return value


def source_info(root=ROOT):
    commit = run(['git', 'rev-parse', 'HEAD'], cwd=root, capture=True).strip()
    epoch = int(run(['git', 'show', '-s', '--format=%ct', 'HEAD'], cwd=root, capture=True).strip())
    dirty = bool(run(['git', 'status', '--porcelain', '--untracked-files=normal'], cwd=root, capture=True).strip())
    return {'commit': commit, 'source_epoch': epoch, 'dirty': dirty}


def require_tag(version, commit, root=ROOT):
    resolved = run(['git', 'rev-parse', '--verify', f'refs/tags/{version}^{{commit}}'], cwd=root, capture=True).strip()
    if resolved != commit:
        raise RuntimeError('Release tag must point to the checked-out source commit.')


def sha256(path):
    with Path(path).open('rb') as source:
        return hashlib.file_digest(source, 'sha256').hexdigest()


def archive(output, entries, epoch):
    """Fixed ordering, ownership, modes and timestamps; no host paths or symlinks.

    An entry's path may be bytes instead of a file path, for rendered files.
    """
    with Path(output).open('wb') as raw:
        with gzip.GzipFile(filename='', fileobj=raw, mode='wb', mtime=0) as zipped:
            with tarfile.open(fileobj=zipped, mode='w', format=tarfile.PAX_FORMAT) as tar:
                for name, path, executable in sorted(entries, key=lambda entry: entry[0]):
                    if name.startswith('/') or '..' in Path(name).parts:
                        raise RuntimeError('Unsafe archive member name.')
                    if isinstance(path, bytes):
                        content = path
                    else:
                        path = Path(path)
                        if path.is_symlink() or not path.is_file():
                            raise RuntimeError(f'Only regular files can be released: {path}')
                        content = path.read_bytes()
                    info = tarfile.TarInfo(name)
                    info.size, info.mtime, info.mode = len(content), epoch, 0o755 if executable else 0o644
                    info.uid = info.gid = 0
                    info.uname = info.gname = ''
                    tar.addfile(info, io.BytesIO(content))


def write_manifest(directory, version, source, assets, images=()):
    metadata = {
        'schema': 2, 'version': version, **source,
        'artifacts': [{'name': name, 'sha256': sha256(directory / name)} for name in sorted(assets)],
        'images': sorted(images, key=lambda image: image['name']),
    }
    (directory / 'manifest.json').write_text(json.dumps(metadata, indent=2, sort_keys=True) + '\n')
    checksums = ''.join(f'{sha256(directory / name)}  {name}\n' for name in sorted([*assets, 'manifest.json']))
    (directory / 'SHA256SUMS').write_text(checksums)


def release_directory(version):
    base = Path(os.environ.get('RELEASE_DIR') or ROOT / 'dist/releases')
    return base.resolve() / version


def image_directory(version):
    """OCI archives of the images; published to the registry, not attached to the Release."""
    base = Path(os.environ.get('IMAGE_DIR') or ROOT / 'dist/images')
    return base.resolve() / version


def release_assets(version):
    """Every file a release must contain besides manifest.json and SHA256SUMS, in publishing order."""
    return [f'veilpost-{version}-install.sh',
            f'veilpost-{version}-deploy.tar.gz',
            *(f'veilpost-{version}-agent-linux-{arch}.tar.gz' for arch in ARCHITECTURES)]


def image_archive(directory, name):
    return Path(directory) / f'veilpost-{name}.oci.tar'


def oci_index_digest(path):
    """The digest of the multi-architecture index an OCI archive holds."""
    with tarfile.open(path) as tar:
        member = tar.getmember('index.json')
        index = json.load(tar.extractfile(member))
    manifests = index.get('manifests', [])
    if len(manifests) != 1 or manifests[0].get('mediaType') not in INDEX_TYPES:
        raise RuntimeError(f'{Path(path).name} must hold exactly one multi-architecture image index.')
    digest = manifests[0].get('digest', '')
    if not DIGEST_PATTERN.fullmatch(digest):
        raise RuntimeError(f'{Path(path).name} has an invalid index digest.')
    return digest


def image_reference(image):
    return f"{image['repository']}@{image['digest']}"


def build_images(version, source, namespace, repository, output):
    """Build every image for all architectures into OCI archives; return their records."""
    output.mkdir(parents=True, exist_ok=True)
    images = []
    for name, dockerfile in IMAGES.items():
        target = f'{namespace}/veilpost-{name}'
        path = image_archive(output, name)
        command = [
            'docker', 'buildx', 'build', '--file', dockerfile,
            '--platform', ','.join(f'linux/{arch}' for arch in ARCHITECTURES),
            '--build-arg', f'VERSION={version}', '--build-arg', f"COMMIT={source['commit']}",
            '--build-arg', f"SOURCE_DATE_EPOCH={source['source_epoch']}",
            # GitHub links a package to its repository through this source.
            '--label', f'org.opencontainers.image.source=https://github.com/{repository}',
            '--annotation', f'index:org.opencontainers.image.source=https://github.com/{repository}',
            '--label', f'org.opencontainers.image.version={version}',
            '--label', f"org.opencontainers.image.revision={source['commit']}",
            '--output', f'type=oci,dest={path},name={target}:{version},rewrite-timestamp=true',
        ]
        if name == 'backend':
            command += ['--build-context', f"gomodcache={ROOT / 'docker/backend/cache'}"]
        run([*command, '.'], cwd=ROOT)
        images.append({'name': name, 'repository': target, 'digest': oci_index_digest(path)})
    return images


def render_compose(text, images):
    """Pin each image by digest; VPN_<NAME>_IMAGE can still point to a mirror."""
    for image in images:
        placeholder = COMPOSE_IMAGE.format(name=image['name'].upper(), lower=image['name'])
        if text.count(placeholder) != 1:
            raise RuntimeError(f"compose.yaml must reference the {image['name']} image once.")
        text = text.replace(placeholder, f"${{VPN_{image['name'].upper()}_IMAGE:-{image_reference(image)}}}")
    if '_IMAGE:?' in text:
        raise RuntimeError('compose.yaml references an image without a digest.')
    return text


def render_script(text, **settings):
    """Fill the release settings of install.sh or veilpost (lines like name='')."""
    for name, value in settings.items():
        if name not in SCRIPT_SETTINGS or not re.fullmatch(r'[A-Za-z0-9_./-]*', value):
            raise RuntimeError(f'Unsafe script setting: {name}')
        lines = [line for line in text.splitlines() if re.fullmatch(rf"{name}='[^']*'", line)]
        if len(lines) != 1:
            raise RuntimeError(f'The script must set {name} once.')
        text = text.replace(lines[0] + '\n', f"{name}='{value}'\n")
    return text


def deploy_files(version, repository, images):
    """The released deployment files: name, content, executable."""
    installer = render_script((DEPLOY / 'install.sh').read_text(), release_version=version, release_repository=repository)
    return [
        ('compose.yaml', render_compose((DEPLOY / 'compose.yaml').read_text(), images).encode(), False),
        ('veilpost', render_script((DEPLOY / 'veilpost').read_text(), release_version=version,
                                   release_repository=repository).encode(), True),
        ('install.sh', installer.encode(), True),
        # Sourced by the database image on its first start; not executable.
        ('database-init.sh', (DEPLOY / 'database-init.sh').read_bytes(), False),
        ('README.md', (ROOT / 'docs/install.md').read_bytes(), False),
    ]


def write_deploy_assets(stage, version, repository, images, epoch):
    """The deployment bundle and the standalone installer that downloads and checks it."""
    bundle = f'veilpost-{version}-deploy.tar.gz'
    archive(stage / bundle, deploy_files(version, repository, images), epoch)
    installer = render_script((DEPLOY / 'install.sh').read_text(), release_version=version,
                              release_repository=repository, bundle_sha256=sha256(stage / bundle))
    path = stage / f'veilpost-{version}-install.sh'
    path.write_text(installer)
    path.chmod(0o755)
    return [path.name, bundle]


def go_build(go, directory, package, binary, architecture, version, commit):
    env = go_environment()
    env.update(CGO_ENABLED='0', GOOS='linux', GOARCH=architecture)
    flags = f'-s -w -X main.version={version} -X main.commit={commit}'
    run([go, 'build', '-mod=readonly', '-trimpath', '-buildvcs=false', '-ldflags', flags,
         '-o', binary, package], cwd=directory, env=env)


def build_release(version):
    version = version_input(version)
    repository = repository_input()
    namespace = image_namespace(repository)
    source = source_info()
    if os.environ.get('CI'):
        if source['dirty']:
            raise RuntimeError('CI releases require a clean working tree.')
        require_tag(version, source['commit'])
    output = release_directory(version)
    images_output = image_directory(version)
    for existing in (output, images_output):
        if existing.exists():
            raise RuntimeError(f'Release output already exists: {existing}; use another RELEASE_DIR or IMAGE_DIR instead of overwriting it.')
    go = go_binary()
    output.parent.mkdir(parents=True, exist_ok=True)
    images_output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix='.release-', dir=output.parent) as temporary, \
            tempfile.TemporaryDirectory(prefix='.images-', dir=images_output.parent) as image_stage:
        stage = Path(temporary)
        images = build_images(version, source, namespace, repository, Path(image_stage))
        assets = write_deploy_assets(stage, version, repository, images, source['source_epoch'])
        for architecture in ARCHITECTURES:
            binary = stage / f'veilpost-agent-{architecture}'
            go_build(go, AGENT, './cmd/veilpost-agent', binary, architecture, version, source['commit'])
            name = f'veilpost-{version}-agent-linux-{architecture}.tar.gz'
            archive(stage / name, [
                ('veilpost-agent', binary, True),
                ('README.md', AGENT / 'README.md', False),
            ], source['source_epoch'])
            binary.unlink()
            assets.append(name)
        if assets != release_assets(version):
            raise RuntimeError('Release assets do not match the expected asset list.')
        # A changed lockfile/source during the build must not get a clean manifest.
        after = source_info()
        if after != source:
            raise RuntimeError('Source state changed during packaging; retry from a stable checkout.')
        write_manifest(stage, version, source, assets, images)
        stage.rename(output)
        Path(image_stage).rename(images_output)
    print(f'Release assets: {output}')
    print(f'Image archives: {images_output}')
    for image in images:
        print(f'  {image_reference(image)}')
    if source['dirty']:
        print('Local preview only: manifest is marked dirty and publishing will be refused.')
    return output


if __name__ == '__main__':
    try:
        build_release(os.environ.get('VERSION', ''))
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as error:
        print(f'ERROR: {error}', file=sys.stderr)
        sys.exit(1)
