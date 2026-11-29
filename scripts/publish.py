"""Publish verified images and immutable release assets for an existing Git tag.

Images go to the container registry with skopeo, assets to a new GitHub
Release with GitHub CLI. Nothing that exists is overwritten.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys

from release import (IMAGES, DIGEST_PATTERN, NAMESPACE_PATTERN, image_archive, image_directory, image_namespace,
                     oci_index_digest, release_assets, release_directory, repository_input, require_tag, sha256,
                     source_info, version_input)
from tooling import ROOT, run

# skopeo messages for a tag or repository that does not exist yet.
ABSENT = ('manifest unknown', 'name unknown', 'not found')


def validate_release(directory, version, source):
    directory = Path(directory)
    if directory.is_symlink():
        raise RuntimeError('Release directory must not be a symlink.')
    metadata_path = directory / 'manifest.json'
    if metadata_path.is_symlink():
        raise RuntimeError('Release manifest must not be a symlink.')
    metadata = json.loads(metadata_path.read_text())
    if (metadata.get('schema') != 2 or metadata.get('version') != version
            or metadata.get('commit') != source['commit'] or metadata.get('dirty') is not False
            or metadata.get('source_epoch') != source['source_epoch']
            or source['dirty']):
        raise RuntimeError('Publishing requires clean sources and a matching version/commit manifest.')
    expected = set(release_assets(version))
    artifacts = metadata.get('artifacts', [])
    if len(artifacts) != len(expected) or {item['name'] for item in artifacts} != expected:
        raise RuntimeError('Release artifact set is incomplete or unexpected.')
    for item in artifacts:
        path = directory / item['name']
        if path.is_symlink() or sha256(path) != item['sha256']:
            raise RuntimeError(f'Artifact checksum mismatch: {item["name"]}')
    files = sorted([*expected, 'manifest.json'])
    checksum_path = directory / 'SHA256SUMS'
    if checksum_path.is_symlink() or checksum_path.read_text() != ''.join(f'{sha256(directory / name)}  {name}\n' for name in files):
        raise RuntimeError('SHA256SUMS does not match the release files.')
    if {path.name for path in directory.iterdir()} != set(files) | {'SHA256SUMS'}:
        raise RuntimeError('Unexpected files in the release directory.')
    return [directory / name for name in [*files, 'SHA256SUMS']]


def validate_images(directory, metadata, namespace):
    """Each image of the manifest, with an OCI archive holding exactly its index."""
    directory = Path(directory)
    images = metadata.get('images', [])
    if sorted(image.get('name') for image in images) != sorted(IMAGES):
        raise RuntimeError('The manifest must list exactly the release images.')
    if directory.is_symlink() or {path.name for path in directory.iterdir()} != {image_archive(directory, name).name for name in IMAGES}:
        raise RuntimeError('Unexpected or missing files in the image directory.')
    for image in images:
        if (image.get('repository') != f"{namespace}/veilpost-{image['name']}" or not NAMESPACE_PATTERN.fullmatch(image['repository'])
                or not DIGEST_PATTERN.fullmatch(image.get('digest', ''))):
            raise RuntimeError(f"Unexpected image record: {image.get('name')}")
        path = image_archive(directory, image['name'])
        if path.is_symlink() or oci_index_digest(path) != image['digest']:
            raise RuntimeError(f"Image archive does not match the manifest: {image['name']}")
    return images


def remote_digest(reference):
    """The digest a registry serves for reference, or None when it does not exist."""
    result = subprocess.run(['skopeo', 'inspect', '--raw', f'docker://{reference}'], capture_output=True)
    if result.returncode != 0:
        message = result.stderr.decode(errors='replace').lower()
        if any(text in message for text in ABSENT):
            return None
        raise RuntimeError(f'Cannot inspect {reference}: {message.strip()[:300]}')
    return 'sha256:' + hashlib.sha256(result.stdout).hexdigest()


def publish_image(image, version, directory):
    """Push one OCI archive under the version tag, keeping its digest."""
    tag = f"{image['repository']}:{version}"
    existing = remote_digest(tag)
    if existing == image['digest']:
        print(f'{tag} already holds {image["digest"]}; not pushed again.')
        return
    if existing is not None:
        raise RuntimeError(f'{tag} exists with another digest; images are never overwritten.')
    run(['skopeo', 'copy', '--all', '--preserve-digests', '--quiet',
         f"oci-archive:{image_archive(directory, image['name'])}", f'docker://{tag}'])
    if remote_digest(f"{image['repository']}@{image['digest']}") != image['digest'] or remote_digest(tag) != image['digest']:
        raise RuntimeError(f'The registry does not serve {tag} with the built digest.')


def publish(version, repository, dry_run=False, root=ROOT):
    version = version_input(version)
    repository = repository_input(repository)
    namespace = image_namespace(repository)
    source = source_info(root)
    require_tag(version, source['commit'], root)
    files = validate_release(release_directory(version), version, source)
    metadata = json.loads((release_directory(version) / 'manifest.json').read_text())
    images = validate_images(image_directory(version), metadata, namespace)
    command = ['gh', 'release', 'create', version, *files, '--repo', repository,
               '--verify-tag', '--target', source['commit'], '--title', version,
               '--generate-notes']
    if '-' in version:
        command.extend(['--prerelease', '--latest=false'])
    if dry_run:
        print(json.dumps({'repository': repository, 'version': version, 'commit': source['commit'],
                          'assets': [str(path) for path in files],
                          'images': [f"{image['repository']}:{version}@{image['digest']}" for image in images]}, indent=2))
        return
    # The released compose.yaml pins these digests, so they are pushed first.
    for image in images:
        publish_image(image, version, image_directory(version))
    # CLI create refuses existing releases. Never upload with --clobber or move tags.
    # Its asset workflow creates a draft, uploads files, then publishes on success.
    run(command, cwd=root)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--dry-run', action='store_true', help='Validate locally without contacting a registry or GitHub.')
    args = parser.parse_args()
    try:
        publish(os.environ.get('VERSION', ''), os.environ.get('GITHUB_REPOSITORY', ''), args.dry_run)
    except (OSError, ValueError, KeyError, RuntimeError, subprocess.SubprocessError) as error:
        print(f'ERROR: {error}', file=sys.stderr)
        sys.exit(1)
