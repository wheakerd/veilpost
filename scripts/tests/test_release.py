from contextlib import redirect_stdout
import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import publish as publishing
from publish import publish, publish_image, validate_images, validate_release
from release import (IMAGES, ROOT, archive, image_archive, image_namespace, oci_index_digest, release_assets,
                     render_compose, render_script, require_tag, sha256, source_info, version_input,
                     write_deploy_assets, write_manifest)

INDEX = 'application/vnd.oci.image.index.v1+json'


def digest_of(name):
    return 'sha256:' + hashlib.sha256(name.encode()).hexdigest()


def fake_oci(path, digest, media_type=INDEX, manifests=1):
    """An OCI archive whose index.json points to one image index."""
    index = json.dumps({'schemaVersion': 2, 'manifests': [{'mediaType': media_type, 'digest': digest, 'size': 1}] * manifests}).encode()
    with tarfile.open(path, 'w') as tar:
        info = tarfile.TarInfo('index.json')
        info.size = len(index)
        tar.addfile(info, io.BytesIO(index))


class ReleaseTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.repo = self.root / 'repo'
        self.repo.mkdir()
        self.git('init', '-q')
        (self.repo / 'source.txt').write_text('fixture source\n')
        self.git('add', '.')
        self.git('-c', 'user.name=Release Test', '-c', 'user.email=release-test@example.invalid',
                 '-c', 'commit.gpgsign=false', 'commit', '-qm', 'fixture')
        self.version = 'v1.2.3-rc.1'
        self.git('tag', self.version)
        self.source = source_info(self.repo)
        self.output = self.root / 'releases' / self.version
        self.output.mkdir(parents=True)
        self.assets = release_assets(self.version)
        for name in self.assets:
            (self.output / name).write_bytes(b'fixture artifact')
        self.images_dir = self.root / 'images' / self.version
        self.images_dir.mkdir(parents=True)
        self.images = [{'name': name, 'repository': f'ghcr.io/example/veilpost-{name}', 'digest': digest_of(name)} for name in IMAGES]
        for image in self.images:
            fake_oci(image_archive(self.images_dir, image['name']), image['digest'])
        write_manifest(self.output, self.version, self.source, self.assets, self.images)
        environment = patch.dict(os.environ, {'RELEASE_DIR': str(self.root / 'releases'), 'IMAGE_DIR': str(self.root / 'images')})
        environment.start()
        self.addCleanup(environment.stop)
        os.environ.pop('VPN_IMAGE_NAMESPACE', None)

    def git(self, *args):
        return subprocess.run(['git', '-c', 'core.hooksPath=/dev/null', *args], cwd=self.repo, check=True,
                              text=True, capture_output=True).stdout.strip()

    def metadata(self):
        return json.loads((self.output / 'manifest.json').read_text())

    def test_semver_and_injection_inputs(self):
        for version in ['v0.1.0', 'v1.2.3-rc.1', 'v1.2.3-beta.2']:
            self.assertEqual(version_input(version), version)
        for version in ['', '1.2.3', 'v01.2.3', 'v1.2.3-01', '../v1.2.3', 'v1.2.3;echo unsafe',
                        'v1.2.3\n', 'v1.2.3+metadata']:
            with self.subTest(version=version), self.assertRaises(ValueError):
                version_input(version)

    def test_release_holds_the_installer_bundle_and_agents_only(self):
        self.assertEqual(self.assets, [f'veilpost-{self.version}-install.sh', f'veilpost-{self.version}-deploy.tar.gz',
                                       f'veilpost-{self.version}-agent-linux-amd64.tar.gz',
                                       f'veilpost-{self.version}-agent-linux-arm64.tar.gz'])
        self.assertFalse(any('frontend' in name or 'linux-amd64.tar.gz' == name.split('-', 2)[-1] for name in self.assets))

    def test_archives_are_reproducible_and_preserve_execution_mode(self):
        source = self.root / 'program'
        source.write_bytes(b'fixture binary')
        first, second = self.root / 'first.tgz', self.root / 'second.tgz'
        archive(first, [('veilpost-agent', source, True), ('rendered.txt', b'rendered', False)], 1700000000)
        os.utime(source, (1800000000, 1800000000))
        archive(second, [('veilpost-agent', source, True), ('rendered.txt', b'rendered', False)], 1700000000)
        self.assertEqual(sha256(first), sha256(second))
        with tarfile.open(first) as tar:
            member = tar.getmember('veilpost-agent')
            self.assertEqual(member.mode, 0o755)
            self.assertEqual(member.uid, 0)
            self.assertEqual(member.mtime, 1700000000)
            self.assertEqual(tar.extractfile('rendered.txt').read(), b'rendered')

    def test_archive_rejects_symlinks_and_traversal(self):
        source = self.root / 'source'
        source.write_text('fixture')
        link = self.root / 'link'
        link.symlink_to(source)
        for name, path in [('veilpost-agent', link), ('../escape', source)]:
            with self.assertRaises(RuntimeError):
                archive(self.root / 'bad.tgz', [(name, path, False)], 1)

    def test_compose_pins_every_image_by_digest(self):
        text = (ROOT / 'deploy/compose.yaml').read_text()
        rendered = render_compose(text, self.images)
        for image in self.images:
            self.assertIn(f"${{VPN_{image['name'].upper()}_IMAGE:-{image['repository']}@{image['digest']}}}", rendered)
        self.assertNotIn('_IMAGE:?', rendered)
        # An image the file does not reference through its placeholder is refused.
        with self.assertRaisesRegex(RuntimeError, 'proxy image once'):
            render_compose(text.replace('VPN_PROXY_IMAGE:?', 'VPN_PROXY_IMAGE:-'), self.images)
        # So is a placeholder left without a digest.
        with self.assertRaisesRegex(RuntimeError, 'without a digest'):
            render_compose(text, self.images[:1])

    def test_script_settings(self):
        for script in ('install.sh', 'veilpost'):
            text = (ROOT / 'deploy' / script).read_text()
            rendered = render_script(text, release_version=self.version, release_repository='example/project')
            self.assertIn(f"release_version='{self.version}'\n", rendered)
            self.assertIn("release_repository='example/project'\n", rendered)
            self.assertEqual(len(rendered.splitlines()), len(text.splitlines()))
        for settings in ({'release_version': "v1'; id; '"}, {'unknown': 'x'}):
            with self.assertRaises(RuntimeError):
                render_script((ROOT / 'deploy/install.sh').read_text(), **settings)
        with self.assertRaisesRegex(RuntimeError, 'bundle_sha256 once'):
            render_script((ROOT / 'deploy/veilpost').read_text(), bundle_sha256='0' * 64)

    def test_deploy_bundle_and_standalone_installer(self):
        stage = self.root / 'stage'
        stage.mkdir()
        names = write_deploy_assets(stage, self.version, 'example/project', self.images, 1700000000)
        self.assertEqual(names, self.assets[:2])
        bundle = stage / names[1]
        with tarfile.open(bundle) as tar:
            members = {member.name: member for member in tar.getmembers()}
            self.assertEqual(sorted(members), ['README.md', 'compose.yaml', 'database-init.sh', 'install.sh', 'veilpost'])
            self.assertEqual(members['veilpost'].mode, 0o755)
            self.assertEqual(members['install.sh'].mode, 0o755)
            self.assertEqual(members['compose.yaml'].mode, 0o644)
            self.assertEqual(members['database-init.sh'].mode, 0o644)
            compose = tar.extractfile('compose.yaml').read().decode()
            inner = tar.extractfile('install.sh').read().decode()
        self.assertIn(f"{self.images[0]['repository']}@{self.images[0]['digest']}", compose)
        # The bundled installer uses the files beside it; the standalone one checks the bundle.
        self.assertIn("bundle_sha256=''\n", inner)
        standalone = (stage / names[0]).read_text()
        self.assertIn(f"bundle_sha256='{sha256(bundle)}'\n", standalone)
        self.assertIn(f"release_version='{self.version}'\n", standalone)
        self.assertTrue(os.access(stage / names[0], os.X_OK))

    def test_oci_archives_hold_one_index(self):
        path = self.root / 'image.tar'
        fake_oci(path, digest_of('x'))
        self.assertEqual(oci_index_digest(path), digest_of('x'))
        for kwargs in ({'media_type': 'application/vnd.oci.image.manifest.v1+json'}, {'manifests': 2}):
            fake_oci(path, digest_of('x'), **kwargs)
            with self.assertRaises(RuntimeError):
                oci_index_digest(path)
        fake_oci(path, 'sha256:short')
        with self.assertRaises(RuntimeError):
            oci_index_digest(path)

    def test_image_namespace(self):
        self.assertEqual(image_namespace('Example-Owner/project'), 'ghcr.io/example-owner')
        with patch.dict(os.environ, {'VPN_IMAGE_NAMESPACE': 'GHCR.io/Owner'}), self.assertRaises(ValueError):
            image_namespace('example/project')

    def test_valid_manifest_and_checksums(self):
        files = validate_release(self.output, self.version, self.source)
        self.assertEqual(len(files), 6)
        self.assertIn(f'veilpost-{self.version}-agent-linux-arm64.tar.gz', [path.name for path in files])
        self.assertEqual(validate_images(self.images_dir, self.metadata(), 'ghcr.io/example'), self.metadata()['images'])

    def test_images_must_match_the_manifest(self):
        fake_oci(image_archive(self.images_dir, 'proxy'), digest_of('other'))
        with self.assertRaisesRegex(RuntimeError, 'does not match'):
            validate_images(self.images_dir, self.metadata(), 'ghcr.io/example')
        with self.assertRaisesRegex(RuntimeError, 'Unexpected image record'):
            validate_images(self.images_dir, self.metadata(), 'ghcr.io/elsewhere')
        metadata = self.metadata()
        metadata['images'] = metadata['images'][:1]
        with self.assertRaisesRegex(RuntimeError, 'exactly the release images'):
            validate_images(self.images_dir, metadata, 'ghcr.io/example')
        (self.images_dir / 'extra.tar').write_text('x')
        with self.assertRaisesRegex(RuntimeError, 'image directory'):
            validate_images(self.images_dir, self.metadata(), 'ghcr.io/example')

    def test_dirty_sources_or_manifest_cannot_publish(self):
        with self.assertRaisesRegex(RuntimeError, 'clean sources'):
            validate_release(self.output, self.version, {**self.source, 'dirty': True})
        write_manifest(self.output, self.version, {**self.source, 'dirty': True}, self.assets, self.images)
        with self.assertRaisesRegex(RuntimeError, 'clean sources'):
            validate_release(self.output, self.version, self.source)

    def test_corrupted_artifacts_and_checksums_cannot_publish(self):
        target = self.output / self.assets[0]
        target.write_bytes(b'tampered')
        with self.assertRaisesRegex(RuntimeError, 'checksum mismatch'):
            validate_release(self.output, self.version, self.source)
        write_manifest(self.output, self.version, self.source, self.assets, self.images)
        (self.output / 'SHA256SUMS').write_text('tampered')
        with self.assertRaisesRegex(RuntimeError, 'SHA256SUMS'):
            validate_release(self.output, self.version, self.source)

    def test_missing_or_extra_assets_cannot_publish(self):
        (self.output / 'private.env').write_text('fixture secret')
        with self.assertRaisesRegex(RuntimeError, 'Unexpected files'):
            validate_release(self.output, self.version, self.source)
        (self.output / 'private.env').unlink()
        metadata = self.metadata()
        metadata['artifacts'][0]['name'] = '../private.env'
        (self.output / 'manifest.json').write_text(json.dumps(metadata))
        with self.assertRaisesRegex(RuntimeError, 'artifact set'):
            validate_release(self.output, self.version, self.source)

    def test_tag_must_match_source_commit(self):
        with self.assertRaisesRegex(RuntimeError, 'tag must point'):
            require_tag(self.version, '0' * 40, self.repo)

    def test_dry_run_never_contacts_a_registry_or_github(self):
        with patch('publish.run') as remote, patch('publish.remote_digest') as registry:
            with redirect_stdout(io.StringIO()) as output:
                publish(self.version, 'example/project', dry_run=True, root=self.repo)
            remote.assert_not_called()
            registry.assert_not_called()
        self.assertIn(f"ghcr.io/example/veilpost-proxy:{self.version}@{digest_of('proxy')}", output.getvalue())

    def test_publish_pushes_images_before_the_release_without_overwriting(self):
        pushed = {}

        def registry(reference):
            name = reference.split('@')[0].split(':')[0] if '@' in reference else reference.rsplit(':', 1)[0]
            return pushed.get(name)

        def run(command, cwd=None):
            if command[0] == 'skopeo':
                repository = command[-1].removeprefix('docker://').rsplit(':', 1)[0]
                pushed[repository] = digest_of(repository.rsplit('-', 1)[1])
        with patch('publish.run', side_effect=run) as remote, patch('publish.remote_digest', side_effect=registry):
            publish(self.version, 'example/project', root=self.repo)
        commands = [call.args[0] for call in remote.call_args_list]
        self.assertEqual([command[0] for command in commands], ['skopeo', 'skopeo', 'gh'])
        for command in commands[:2]:
            self.assertEqual(command[1:5], ['copy', '--all', '--preserve-digests', '--quiet'])
            self.assertTrue(command[-1].endswith(f':{self.version}'))
        release = commands[2]
        self.assertEqual(release[:4], ['gh', 'release', 'create', self.version])
        self.assertIn('--verify-tag', release)
        self.assertIn('--prerelease', release)
        self.assertNotIn('--clobber', release)

    def test_existing_image_tags(self):
        image = self.images[0]
        with patch('publish.remote_digest', return_value=image['digest']), patch('publish.run') as remote:
            with redirect_stdout(io.StringIO()):
                publish_image(image, self.version, self.images_dir)
            remote.assert_not_called()
        with patch('publish.remote_digest', return_value=digest_of('other')), patch('publish.run') as remote:
            with self.assertRaisesRegex(RuntimeError, 'never overwritten'):
                publish_image(image, self.version, self.images_dir)
            remote.assert_not_called()
        # A push the registry does not serve back with the same digest fails.
        with patch('publish.remote_digest', side_effect=[None, digest_of('other'), digest_of('other')]), patch('publish.run'):
            with self.assertRaisesRegex(RuntimeError, 'built digest'):
                publish_image(image, self.version, self.images_dir)

    def test_absent_and_failing_registry_lookups(self):
        for stderr, expected in ((b'manifest unknown', None), (b'Error: name unknown: repository', None)):
            with patch('publish.subprocess.run', return_value=subprocess.CompletedProcess([], 1, b'', stderr)):
                self.assertEqual(publishing.remote_digest('ghcr.io/example/x:v1'), expected)
        with patch('publish.subprocess.run', return_value=subprocess.CompletedProcess([], 1, b'', b'unauthorized')):
            with self.assertRaisesRegex(RuntimeError, 'Cannot inspect'):
                publishing.remote_digest('ghcr.io/example/x:v1')
        with patch('publish.subprocess.run', return_value=subprocess.CompletedProcess([], 0, b'{"raw":1}', b'')):
            self.assertEqual(publishing.remote_digest('ghcr.io/example/x:v1'), 'sha256:' + hashlib.sha256(b'{"raw":1}').hexdigest())


if __name__ == '__main__':
    unittest.main()
