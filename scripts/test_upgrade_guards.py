#!/usr/bin/env python3
"""Exercise upgrade checks without changing an installation or invoking Docker."""
import hashlib
from pathlib import Path
import struct
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
CHECK = ROOT / 'shared/core-upgrade-preflight.sh'
EXISTING = ROOT / 'shared/lib/existing.sh'

class UpgradeGuards(unittest.TestCase):
    def check_headers(self, headers, expected):
        with tempfile.TemporaryDirectory(prefix='fp upgrade ') as tmp:
            root = Path(tmp)
            for name, content in headers.items():
                file = root / 'fractal' / '218' / name
                file.parent.mkdir(parents=True, exist_ok=True)
                file.write_bytes(content)
            before = {p: hashlib.sha256(p.read_bytes()).hexdigest() for p in root.rglob('*.fpf')}
            result = subprocess.run(['sh', str(CHECK), str(root)], capture_output=True, text=True)
            self.assertEqual(result.returncode == 0, expected, result.stderr)
            self.assertEqual(before, {p: hashlib.sha256(p.read_bytes()).hexdigest() for p in root.rglob('*.fpf')})

    @staticmethod
    def header(points=1, marker=True):
        data = bytearray(256)
        data[:8] = b'FPFILE01'
        struct.pack_into('<Q', data, 48, points)
        if marker: data[248:252] = b'WLS1'
        return data

    def test_current_headers_pass_without_modification(self):
        self.check_headers({'a.fpf': self.header() + b'payload'}, True)

    def test_empty_database_and_empty_legacy_partition_pass(self):
        self.check_headers({}, True)
        self.check_headers({'empty.fpf': self.header(points=0, marker=False)}, True)

    def test_legacy_history_fails_before_replacement(self):
        self.check_headers({'a.fpf': self.header(), 'legacy with spaces.fpf': self.header(marker=False)}, False)

    def test_truncated_and_unknown_headers_fail_closed(self):
        self.check_headers({'truncated.fpf': b'FPFILE01'}, False)
        self.check_headers({'unknown.fpf': b'x' * 256}, False)

    # The functions stop and start containers by their fixed names. A test that
    # brings no docker of its own gets this one, never the machine's.
    NO_DOCKER = 'docker() { return 1; }\n'

    def shell(self, script):
        return subprocess.run(['bash', '-c', f'. "{EXISTING}"\n{self.NO_DOCKER}log_error() {{ echo "$*" >&2; }}\n' + script], capture_output=True, text=True)

    def test_healthy_container_passes(self):
        result = self.shell('docker() { echo "running healthy"; }; fp_wait_upgrade_container example 1')
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_failed_or_missing_application_health_fails(self):
        for state in ['restarting unhealthy', 'running unhealthy', 'exited unhealthy', 'running missing', 'missing']:
            with self.subTest(state=state):
                result = self.shell(f'docker() {{ echo "{state}"; }}; fp_wait_upgrade_container example 1')
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('Previous images are retained', result.stderr)

    def test_health_timeout_fails(self):
        result = self.shell('fp_wait_upgrade_container example 0')
        self.assertNotEqual(result.returncode, 0)

    def test_not_applicable_and_failed_upgrade_are_distinct(self):
        self.assertEqual(self.shell('FP_INSTALL_ACTION=install; fp_try_upgrade_fastpath /missing').returncode, 1)
        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / 'compose.yml').write_text('services: {}')
            result = self.shell(f'FP_INSTALL_ACTION=upgrade; fp_registry_ensure_access() {{ return 1; }}; fp_try_upgrade_fastpath "{tmp}"')
            self.assertEqual(result.returncode, 2)

    def test_unfinished_rollback_never_falls_through_to_the_full_installer(self):
        # compose.yml is off its path during a rollback, which alone reads as "no
        # stack here" (return 1) and would run the full installer on the data.
        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / 'rollback').mkdir()
            (Path(tmp) / 'rollback' / 'IN_PROGRESS').write_text('{}')
            result = self.shell(f'FP_INSTALL_ACTION=upgrade; fp_try_upgrade_fastpath "{tmp}"')
            self.assertEqual(result.returncode, 2)
            self.assertIn('fp rollback', result.stderr)

    # ── The move of the services' records into the database ────────────────
    def stack(self, tmp, files=('ai-gateway-data/conversations.db', 'ai-engine-data/db/fp-agentics.db',
                                'copilot-data/command-center.db')):
        home = Path(tmp) / 'stack home'
        (home / 'data').mkdir(parents=True)
        (home / '.env').write_text(f'FP_DATA_DIR={home}/data\n')
        (home / 'compose.yml').write_text('services: {}\n')
        for name in files:
            file = home / name
            file.parent.mkdir(parents=True, exist_ok=True)
            file.write_text('old record')
        return home

    def fake_fp(self, home, body):
        fp = home / 'bin' / 'fp'
        fp.parent.mkdir(exist_ok=True)
        fp.write_text('#!/bin/sh\n' + body)
        fp.chmod(0o755)

    # What fp leaves: the records under names of its own.
    ARCHIVE = ('t=$(mktemp -d); mkdir -p "$t/gateway" "$t/engine/db" "$t/copilot"\n'
               'cp "$FP_HOME"/ai-gateway-data/conversations.db "$t/gateway/"; cp "$FP_HOME"/ai-engine-data/db/fp-agentics.db "$t/engine/db/"\n'
               'cp "$FP_HOME"/copilot-data/command-center.db "$t/copilot/"; tar -C "$t" -czf "$out" .; rm -rf "$t"\n')
    LOGS = 'log_step() { :; }; log_info() { echo "$*"; }; log_error() { echo "$*" >&2; }; log_warn() { echo "$*" >&2; }; log_success() { echo "$*"; }\n'

    def test_a_backup_is_made_before_the_first_move_and_holds_no_core(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp)
            self.fake_fp(home, 'echo "$FP_HOME|$*" > "$FP_HOME/called"; for a; do out="$a"; done; ' + self.ARCHIVE)
            result = self.shell(self.LOGS + f'fp_backup_before_database_move "{home}" && echo "made:$_FP_DB_MOVE_BACKUP"')
            self.assertEqual(result.returncode, 0, result.stderr)
            made = list((home / 'backups').glob('before-database-*.tar.gz'))
            self.assertEqual(len(made), 1)
            self.assertIn(f'made:{made[0]}', result.stdout)
            self.assertEqual(made[0].stat().st_mode & 0o777, 0o600)   # it holds .env
            called = (home / 'called').read_text()
            self.assertTrue(called.startswith(f'{home}|backup --skip-core '), called)

    # Docker that knows each service's state, and records what was done to it.
    STATES = r"""
docker() {
  case "$1" in
    inspect) for a; do n="$a"; done; f="$DIR/state-$n"; [ -f "$f" ] || return 1
      case "$*" in *RestartCount*) cat "$f" ;; *) cut -d" " -f1,2 "$f" ;; esac ;;
    stop) for a; do n="$a"; done; echo "stop $n" >> "$DIR/did"; [ "${NOSTOP:-}" != "$n" ] || return 1; echo "exited none 0" > "$DIR/state-$n" ;;
    start) echo "start $2" >> "$DIR/did" ;;
    compose) echo "${SERVICES:-ai-gateway ai-engine copilot}" | tr ' ' '\n' ;;
    *) echo "docker $*" >> "$DIR/did" ;;
  esac
}
"""

    def states(self, tmp, gateway='running healthy 0', engine='running healthy 0', copilot='running healthy 0'):
        for name, state in (('ai-gateway', gateway), ('ai-engine', engine), ('copilot', copilot)):
            if state: (Path(tmp) / f'state-falconpulsar-{name}').write_text(state + '\n')
        return self.LOGS + f'DIR="{tmp}"\n' + self.STATES

    def did(self, tmp):
        file = Path(tmp) / 'did'
        return file.read_text().splitlines() if file.exists() else []

    def test_a_failed_backup_stops_the_upgrade_before_anything_changes(self):
        # fp fails, writes nothing, or is not there; and the files cannot be copied either.
        for body in ['exit 3\n', 'exit 0\n', None]:
            with self.subTest(body=body), tempfile.TemporaryDirectory() as tmp:
                home = self.stack(tmp)
                if body is not None: self.fake_fp(home, body)
                before = (home / 'compose.yml').read_text()
                result = self.shell(self.states(tmp) + 'fp_registry_ensure_access() { return 0; }\n'
                                    '_fp_run_fp() { shift; case "$1" in /bin/sh) return 1;; esac; "$@"; }\n'
                                    'fp_compose_pull_with_retry() { echo "docker pull" >&2; return 2; }\n'
                                    f'FP_INSTALL_ACTION=upgrade REPO_ROOT="{ROOT}"; fp_try_upgrade_fastpath "{home}"')
                self.assertEqual(result.returncode, 2, result.stderr)
                self.assertIn('Nothing was changed', result.stderr)
                self.assertNotIn('docker pull', result.stderr)
                self.assertEqual((home / 'compose.yml').read_text(), before)
                self.assertEqual(list((home / 'backups').glob('*')) if (home / 'backups').exists() else [], [])
                # What was stopped for the copy runs again.
                did = self.did(tmp)
                self.assertEqual(sorted(d[6:] for d in did if d.startswith('start ')),
                                 sorted(d[5:] for d in did if d.startswith('stop ')))
                self.assertEqual(len(did), 6, did)

    def test_a_service_that_keeps_failing_is_stopped_before_fp_makes_the_backup(self):
        # A site that got the new images without the database: this is the
        # upgrade that repairs it, and an old fp cannot copy a restarting service.
        body = ('grep -q -e restarting -e unhealthy "$DIR"/state-* && exit 1\n'
                'for a; do out="$a"; done; ' + self.ARCHIVE)
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp)
            self.fake_fp(home, body)
            result = self.shell(self.states(tmp, gateway='restarting unhealthy 9', engine='running unhealthy 0') +
                                f'export DIR; fp_backup_before_database_move "{home}"; echo "rc:$?"')
            self.assertIn('rc:0', result.stdout, result.stderr)
            self.assertEqual(self.did(tmp), ['stop falconpulsar-ai-gateway', 'stop falconpulsar-ai-engine'])  # the healthy one runs on
            self.assertEqual(len(list((home / 'backups').glob('before-database-*.tar.gz'))), 1)

    def test_the_files_are_copied_when_fp_cannot_make_the_backup(self):
        for body in ['echo half > "$4"; exit 3\n', None]:
            with self.subTest(body=body), tempfile.TemporaryDirectory() as tmp:
                home = self.stack(tmp)
                (home / 'ai-gateway-data/conversations.db-wal').write_text('latest')
                if body is not None: self.fake_fp(home, body)
                result = self.shell(self.states(tmp) + f'fp_backup_before_database_move "{home}"; echo "rc:$? [$_FP_DB_MOVE_BACKUP]"')
                made = list((home / 'backups').glob('*'))
                self.assertEqual(len(made), 1, result.stderr)
                self.assertTrue(made[0].name.startswith('files-before-database-'))
                self.assertIn(f'rc:0 [{made[0]}]', result.stdout)
                self.assertEqual(made[0].stat().st_mode & 0o777, 0o600)   # it holds .env
                import tarfile
                with tarfile.open(made[0]) as tar: names = {'/' + n for n in tar.getnames()}
                self.assertEqual(names, {str(home / n) for n in (
                    '.env', 'compose.yml', 'ai-gateway-data/conversations.db', 'ai-gateway-data/conversations.db-wal',
                    'ai-engine-data/db/fp-agentics.db', 'copilot-data/command-center.db')})
                self.assertEqual([d.split()[0] for d in self.did(tmp)], ['stop'] * 3 + ['start'] * 3)  # no copy under a running service

    def test_the_journals_are_listed_after_the_services_stopped(self):
        # A clean stop removes one, a hard one leaves one that was not there.
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp)
            (home / 'copilot-data/command-center.db-wal').write_text('gone at the stop')
            stop = (f'eval "$(declare -f docker | sed "1s/docker/told/")"; docker() {{ if [ "$1" = stop ]; then rm -f "{home}/copilot-data/command-center.db-wal"; '
                    f'echo late > "{home}/ai-gateway-data/conversations.db-wal"; fi; told "$@"; }}\n')
            result = self.shell(self.states(tmp) + stop + f'fp_backup_before_database_move "{home}"; echo "rc:$?"')
            self.assertIn('rc:0', result.stdout, result.stderr)
            names = self.archived(home)
            self.assertIn('conversations.db-wal', names)
            self.assertNotIn('command-center.db-wal', names)

    def archived(self, home):
        import tarfile
        with tarfile.open(next((home / 'backups').glob('files-*.tar.gz'))) as tar:
            return [Path(n).name for n in tar.getnames()]

    def test_an_fp_that_does_not_know_a_record_does_not_make_the_backup(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp)
            (home / 'ai-gateway-data/outside.db').write_text('newer than this fp')
            self.fake_fp(home, 'for a; do out="$a"; done; ' + self.ARCHIVE)
            result = self.shell(self.states(tmp) + f'fp_backup_before_database_move "{home}"; echo "rc:$?"')
            self.assertIn('rc:0', result.stdout, result.stderr)
            self.assertIn('outside.db', self.archived(home))

    def test_the_records_are_found_however_env_names_their_folders(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp)
            paths = {str(home / n) for n in ('ai-gateway-data/conversations.db', 'ai-engine-data/db/fp-agentics.db', 'copilot-data/command-center.db')}
            (home / 'data').rmdir()
            (Path(tmp) / 'disk/data').mkdir(parents=True)
            (home / 'data').symlink_to(Path(tmp) / 'disk/data')
            for env in (f'FP_DATA_DIR={home}/data\r\n', f'FP_DATA_DIR="{home}/data"\n', f"FP_DATA_DIR='{home}/data/'\n",
                        f'FP_DATA_DIR={home}/data\nFP_COPILOT_DATA_DIR={home}/data-x/../copilot-data\n',
                        f'FP_DATA_DIR={home}/data\nFP_GATEWAY_DATA_DIR=./ai-gateway-data\n'):
                with self.subTest(env=env):
                    (home / 'data-x').mkdir(exist_ok=True)
                    (home / '.env').write_bytes(env.encode())
                    found = self.shell(f'_fp_legacy_store_paths "{home}"').stdout.splitlines()
                    self.assertLessEqual(paths, set(found))

    def test_an_interrupted_upgrade_starts_again_what_it_stopped(self):
        for signal in ('INT', 'TERM', 'HUP'):
            with self.subTest(signal=signal), tempfile.TemporaryDirectory() as tmp:
                result = self.shell(self.states(tmp) + '_fp_upgrade_fastpath_run() { _fp_stop_record_services all; kill -%s $$; sleep 5; }\n'
                                    'fp_try_upgrade_fastpath "$DIR"; echo went on' % signal)
                self.assertEqual(result.returncode, 130)
                self.assertNotIn('went on', result.stdout)
                self.assertEqual(len([d for d in self.did(tmp) if d.startswith('start ')]), 3)

    def test_no_copy_is_made_under_a_service_that_does_not_stop(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp)
            result = self.shell(self.states(tmp) + f'NOSTOP=falconpulsar-ai-engine; fp_backup_before_database_move "{home}"; echo "rc:$?"')
            self.assertIn('rc:1', result.stdout)
            self.assertEqual(list((home / 'backups').glob('*')), [])

    def test_the_first_copy_into_the_database_may_take_its_time_but_not_fail(self):
        def wait(states, after='', env=''):
            with tempfile.TemporaryDirectory() as tmp:
                return self.shell(self.states(tmp, **states) + f'sleep() {{ n=$((${{n:-0}}+1)); {after} }}\n'
                                  f'{env or ':'}; fp_wait_database_move "{tmp}" "" 5; echo "rc:$?"')
        ready = 'if [ $n -ge 2 ]; then echo "running healthy 0" > "$DIR/state-falconpulsar-ai-engine"; fi;'
        # Docker says unhealthy while the Engine copies: it is waited for.
        self.assertIn('rc:0', wait({'engine': 'running unhealthy 0', 'copilot': None}, ready).stdout)
        # It failed in an earlier life, and copies now.
        self.assertIn('rc:0', wait({'engine': 'running starting 9'}, ready).stdout)
        again = 'echo "restarting unhealthy $n" > "$DIR/state-falconpulsar-ai-gateway";'
        result = wait({'gateway': 'restarting unhealthy 0'}, again)
        self.assertIn('rc:1', result.stdout)
        self.assertIn('docker logs --tail 20 falconpulsar-ai-gateway', result.stderr)
        self.assertIn('rc:1', wait({'copilot': 'exited none 0'}).stdout)
        # Command Center was switched off; its old container is nobody's concern.
        self.assertIn('rc:0', wait({'copilot': 'exited none 0'}, env='SERVICES="ai-gateway ai-engine"').stdout)
        self.assertIn('rc:1', wait({'engine': 'running starting 0'}, 'command sleep 1;').stdout)   # the limit

    def test_core_is_checked_when_its_container_was_removed(self):
        docker = ('docker() { case "$1" in compose) echo core:new;; inspect) return 1;; run) cat >/dev/null; echo "$*";; esac; }\n')
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp)
            call = self.LOGS + docker + f'REPO_ROOT="{ROOT}"; fp_core_upgrade_preflight "{home}"; echo "rc:$?"'
            self.assertIn('rc:1', self.shell(call).stdout)            # .env names no user
            with (home / '.env').open('a') as env: env.write('FP_UID=1500\nFP_GID=1501\n')
            out = self.shell(call).stdout
            self.assertIn('rc:0', out)
            self.assertIn(f'--mount type=bind,source={home}/data,target=/data,readonly --user 1500:1501', out)

    def test_a_published_script_asks_the_terminal_when_it_is_piped(self):
        bundle = subprocess.run(['bash', str(ROOT / '.github/scripts/bundle.sh'), 'linux'], capture_output=True, text=True, check=True).stdout
        head = bundle[:bundle.index('# Extract the embedded')]
        script = head + 'read -r answer || answer=none\necho "answer:$answer args:$*"\nexit 7\n'
        result = subprocess.run(['setsid', 'bash', '-s', '--', 'a', 'b c'], input=script, capture_output=True, text=True)
        self.assertEqual((result.returncode, result.stdout.strip()), (7, 'answer:none args:a b c'), result.stderr)
        # bash -c "$(curl ...)" has its script already: nothing is read from the keyboard.
        result = subprocess.run(['bash', '-c', script, 'x', 'a'], stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=20)
        self.assertEqual((result.returncode, result.stdout.strip()), (7, 'answer:none args:a'), result.stderr)

    def test_home_moves_every_data_folder_that_was_not_named(self):
        # One left at the default place belonged to nobody, and the Engine could not start.
        text = (ROOT / 'linux/install.sh').read_text()
        head = text[text.index('for _fp_var in FP_DATA_DIR'):text.index('# AI Engine is now a STANDARD service')]
        args = text[text.index('while [ $# -gt 0 ]; do'):text.index('        --data-dir)')] + 'esac; done\n'
        show = 'echo "$FP_DATA_DIR $FP_GATEWAY_DATA_DIR $FP_ENGINE_DATA_DIR ${FP_COPILOT_DATA_DIR:-}"\n'
        for flags, want in (('--home /srv/fp', '/srv/fp/data /srv/fp/ai-gateway-data /mnt/engine /srv/fp/copilot-data'),
                            ('--user ann', '/home/ann/data /home/ann/ai-gateway-data /mnt/engine /home/ann/copilot-data')):
            result = subprocess.run(['bash', '-c', f'FP_HOME=/home/x; FP_INSTALL_MODEL=system; FP_ENGINE_DATA_DIR=/mnt/engine\nset -- {flags}\n' + head + args + show],
                                    capture_output=True, text=True)
            self.assertEqual(result.stdout.strip(), want, result.stderr)

    def test_no_backup_when_there_is_nothing_to_move_or_the_operator_holds_a_copy(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=('ai-gateway-data/conversations.db.migrated-20261204T124033Z',
                                          'ai-engine-data/db/catalog-cache.db'))
            self.fake_fp(home, 'exit 9\n')
            result = self.shell(self.LOGS + f'fp_backup_before_database_move "{home}"; echo "rc:$?"')
            self.assertIn('rc:0', result.stdout)
            self.assertFalse((home / 'backups').exists())
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp)
            self.fake_fp(home, 'exit 9\n')
            result = self.shell(self.LOGS + f'FP_SKIP_DATABASE_MOVE_BACKUP=1; fp_backup_before_database_move "{home}"; echo "rc:$?"')
            self.assertIn('rc:0', result.stdout)
            self.assertIn('no backup is made', result.stderr)

    def test_a_failed_upgrade_puts_back_only_the_files_it_renamed(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=(
                'ai-gateway-data/conversations.db.migrated-20261204T124033Z',       # this upgrade
                'ai-gateway-data/ssr.db.migrated-20261101T000000Z',                 # an earlier one
                'ai-gateway-data/proposals.db.migrated-20261204T124040Z',           # its name is taken
                'ai-gateway-data/proposals.db',
                'ai-engine-data/db/fp-agentics.db.migrated-20261204T124030Z',
                'ai-engine-data/db/fp-agentics.db.migrated-20261204T124030Z-journal',
                'copilot-data/command-center.db.migrated-20261204T124029Z'))
            (home / 'ai-gateway-data/proposals.db').write_text('in use')
            result = self.shell(self.LOGS + f'_FP_DB_MOVE_SINCE=20261204T124000Z; _FP_DB_MOVE_BACKUP=/b.tar.gz; fp_database_move_failed "{home}"')
            self.assertEqual(result.returncode, 0, result.stderr)
            names = sorted(str(f.relative_to(home)) for f in home.rglob('*.db*'))
            self.assertEqual(names, [
                'ai-engine-data/db/fp-agentics.db', 'ai-engine-data/db/fp-agentics.db-journal',
                'ai-gateway-data/conversations.db',
                'ai-gateway-data/proposals.db', 'ai-gateway-data/proposals.db.migrated-20261204T124040Z',
                'ai-gateway-data/ssr.db.migrated-20261101T000000Z',
                'copilot-data/command-center.db'])
            self.assertEqual((home / 'ai-gateway-data/proposals.db').read_text(), 'in use')
            self.assertIn('4 file(s) are back', result.stderr)
            self.assertIn('/b.tar.gz', result.stderr)
            # An upgrade that moved nothing says nothing and touches nothing.
            quiet = self.shell(self.LOGS + f'_FP_DB_MOVE_SINCE=""; fp_database_move_failed "{home}"')
            self.assertEqual((quiet.returncode, quiet.stderr), (0, ''))

    DOCKER = ('docker() { case "$1" in volume) return "${VOL:-0}";; compose) echo up >> "$CALLS"; return 0;;\n'
              '  exec) cat >/dev/null; printf "%s\\n" "$COPIES"; return "${EXEC:-0}";; *) echo "running healthy";; esac; }\n'
              'log_error() { echo "$*" >&2; }\n')

    def second(self, home, copies, env='', then=':'):
        calls = Path(home).parent / 'calls'
        calls.write_text('')
        result = self.shell(self.LOGS + self.DOCKER + f'CALLS="{calls}"; COPIES="{copies}"; {env}\n'
                            f'_fp_remember_put_back "{home}"; {then}; fp_check_second_database_move "{home}" ""; echo "rc:$?"')
        return result, calls.read_text()

    def test_a_second_attempt_stops_and_names_the_files_the_database_already_holds(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=('ai-gateway-data/conversations.db', 'ai-gateway-data/ssr.db',
                                          'ai-engine-data/db/fp-agentics.db', 'copilot-data/command-center.db'))
            result, _ = self.second(home, 'engine|27\ncopilot|0\ngateway|conversations.db\ngateway|ai_config.db')
            self.assertIn('rc:1', result.stdout)
            self.assertIn('No service was changed', result.stderr)
            self.assertIn('FP_DATABASE_MOVE=use-database', result.stderr)
            self.assertIn('FP_DATABASE_MOVE=use-files', result.stderr)
            named = [line.strip() for line in result.stderr.splitlines() if line.startswith('  /')]
            self.assertEqual(named, [f'{home}/ai-gateway-data/conversations.db', f'{home}/ai-engine-data/db/fp-agentics.db'])

    def test_a_second_attempt_asks_nothing_about_files_a_failed_upgrade_put_back(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=('ai-gateway-data/conversations.db.migrated-20261204T124033Z',
                                          'ai-gateway-data/ssr.db.migrated-20261204T124033Z'))
            for _ in range(2):      # failing twice forgets nothing
                self.shell(self.LOGS + f'_FP_DB_MOVE_SINCE=20261204T124000Z; fp_database_move_failed "{home}"')
            copies = 'gateway|conversations.db\ngateway|ssr.db'
            result, _ = self.second(home, copies)
            self.assertIn('rc:0', result.stdout, result.stderr)
            # The upgrade's own backup may tidy a journal into the file.
            result, _ = self.second(home, copies, then=f'echo tidied > "{home}/ai-gateway-data/ssr.db"')
            self.assertIn('rc:0', result.stdout, result.stderr)
            self.shell(f'cp "{home}/ai-gateway-data/conversations.db" "{home}/ai-gateway-data/ssr.db"')
            # fp, which may do that, is not asked for a backup of such files.
            self.fake_fp(home, 'echo asked > "$FP_HOME/asked"; exit 1\n')
            result = self.shell(self.states(tmp) + f'_fp_remember_put_back "{home}"; fp_backup_before_database_move "{home}"; echo "rc:$?"')
            self.assertIn('rc:0', result.stdout, result.stderr)
            self.assertFalse((home / 'asked').exists())
            # The previous version ran in between and wrote to one of them.
            (home / 'ai-gateway-data/ssr.db').write_text('new work')
            result, _ = self.second(home, copies)
            self.assertIn('rc:1', result.stdout)
            self.assertEqual([l.strip() for l in result.stderr.splitlines() if l.startswith('  /')], [f'{home}/ai-gateway-data/ssr.db'])

    def test_a_second_attempt_goes_on_when_the_operator_chose_the_database(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp)
            result, _ = self.second(home, 'engine|27\ncopilot|7\ngateway|conversations.db', 'FP_DATABASE_MOVE=use-database')
            self.assertIn('rc:0', result.stdout)
            self.assertIn('are not read', result.stderr)
            self.assertIn(f'{home}/copilot-data/command-center.db', result.stderr)

    # A database that answers by statement, and records what changed it.
    DOCKER_SQL = r'''
docker() {
  case "$1" in
    volume) return 0 ;;
    compose) shift; echo "compose $*" >> "$CALLS"; return 0 ;;
    exec)
      local sql=""
      while [ $# -gt 0 ]; do if [ "$1" = "-c" ]; then sql="$2"; fi; shift; done
      if [ -z "$sql" ]; then cat >/dev/null; printf "%s\n" "$COPIES"; return 0; fi
      case "$sql" in
        "select count(*)"*) if [ -n "${EMPTY:-}" ] && [ "${sql%"'$EMPTY'"}" != "$sql" ]; then echo 0; else echo 5; fi ;;
        "select 1 from pg_namespace"*) ;;
        *) echo "sql $sql" >> "$CALLS"
           if [ -n "${REFUSE:-}" ] && [ "${sql#"$REFUSE"}" != "$sql" ]; then return 1; fi ;;
      esac ;;
    *) echo "running healthy" ;;
  esac
}
date() { echo 20261205_101500; }
log_error() { echo "$*" >&2; }
'''

    def use_files(self, home, copies, env=''):
        calls = Path(home).parent / 'calls'
        calls.write_text('')
        result = self.shell(self.LOGS + self.DOCKER_SQL + f'CALLS="{calls}"; COPIES="{copies}"; FP_DATABASE_MOVE=use-files; {env}\n'
                            f'fp_check_second_database_move "{home}" "--profile copilot"; echo "rc:$?"')
        return result, calls.read_text().splitlines()

    def test_use_files_stops_the_owners_and_sets_their_records_aside(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=('ai-gateway-data/conversations.db', 'ai-gateway-data/ssr.db',
                                          'ai-engine-data/db/fp-agentics.db', 'copilot-data/command-center.db'))
            result, calls = self.use_files(home, 'engine|27\ncopilot|0\ngateway|conversations.db')
            self.assertIn('rc:0', result.stdout, result.stderr)
            self.assertEqual(calls, [
                'compose --profile copilot up -d postgres',
                'compose --profile copilot stop ai-gateway ai-engine',
                'sql alter schema gateway rename to gateway_pre_restore_20261205_101500; create schema gateway authorization gateway',
                'sql alter schema gateway_history rename to gateway_history_pre_restore_20261205_101500; create schema gateway_history authorization gateway',
                'sql alter schema engine rename to engine_pre_restore_20261205_101500; create schema engine authorization engine'])
            self.assertIn('These are read', result.stderr)
            self.assertIn('set aside, not dropped: gateway_pre_restore_20261205_101500 gateway_history_pre_restore_20261205_101500 '
                          'engine_pre_restore_20261205_101500. fp cleanup lists it', result.stderr)
            # Command Center's record holds no row: it is not named and not touched.
            self.assertNotIn('copilot_pre_restore', result.stderr)

    def test_use_files_leaves_a_schema_with_no_table_as_it_is(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=('ai-gateway-data/conversations.db',))
            result, calls = self.use_files(home, 'gateway|conversations.db', 'EMPTY=gateway_history')
            self.assertIn('rc:0', result.stdout, result.stderr)
            self.assertEqual([c for c in calls if c.startswith('sql')],
                             ['sql alter schema gateway rename to gateway_pre_restore_20261205_101500; create schema gateway authorization gateway'])

    def test_use_files_refuses_when_a_gateway_file_the_database_copied_is_not_here(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=('ai-gateway-data/conversations.db',))
            result, calls = self.use_files(home, 'gateway|conversations.db\ngateway|knowledge.db')
            self.assertIn('rc:1', result.stdout)
            self.assertIn('knowledge.db', result.stderr)
            self.assertIn('No service was changed', result.stderr)
            self.assertEqual(calls, ['compose --profile copilot up -d postgres'])

    def test_use_files_stops_when_a_service_or_a_rename_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=('ai-engine-data/db/fp-agentics.db', 'copilot-data/command-center.db'))
            result, calls = self.use_files(home, 'engine|3\ncopilot|2', 'REFUSE="alter schema copilot"')
            self.assertIn('rc:1', result.stdout)
            self.assertIn('could not be set aside (schema copilot)', result.stderr)
            self.assertIn('still in the database: engine_pre_restore_20261205_101500', result.stderr)
            self.assertIn('stopped and were not started again: ai-engine copilot', result.stderr)
            self.assertTrue((home / 'copilot-data/command-center.db').exists())

    def test_a_first_attempt_is_not_stopped(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp)
            # The database is there and empty: the installer added it before the services moved.
            result, calls = self.second(home, 'engine|0\ncopilot|0')
            self.assertEqual((result.stdout.strip(), result.stderr), ('rc:0', ''))
            self.assertEqual(calls, 'up\n')
            # No volume: the database is not started to be asked.
            result, calls = self.second(home, 'engine|9', 'VOL=1')
            self.assertEqual((result.stdout.strip(), calls), ('rc:0', ''))
        with tempfile.TemporaryDirectory() as tmp:   # nothing left to move
            home = self.stack(tmp, files=('ai-gateway-data/ssr.db.migrated-20261204T124033Z',))
            result, calls = self.second(home, 'engine|9\ngateway|ssr.db')
            self.assertEqual((result.stdout.strip(), calls), ('rc:0', ''))

    def test_a_database_that_cannot_be_asked_stops_the_upgrade(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp)
            result, _ = self.second(home, '', 'EXEC=2')
            self.assertIn('rc:1', result.stdout)
            self.assertIn('could not be asked', result.stderr)

    # ── The rollback point the upgrade takes first ─────────────────────────
    # A fake fp that can take a point: it says so in its help, and writes every
    # call it gets to <home>/calls.
    CAPABLE = ('[ -n "$FP_HOME" ] && echo "$*" >> "$FP_HOME/calls"\n'
               'case "$*" in "rollback --help") echo "  --take   take a rollback point";; esac\n')
    UPGRADE = ('fp_registry_ensure_access() { return 0; }; docker() { echo "docker $*" >&2; }\n'
               'fp_compose_pull_with_retry() { echo "docker pull" >&2; return 2; }\n')

    def upgrade(self, home, env=''):
        return self.shell(self.LOGS + self.UPGRADE +
                          f'{env} FP_INSTALL_ACTION=upgrade REPO_ROOT="{ROOT}"; fp_try_upgrade_fastpath "{home}"')

    def calls(self, home):
        # The question "can you take a point?" is asked first; it changes nothing.
        lines = (home / 'calls').read_text().splitlines() if (home / 'calls').exists() else []
        return [line for line in lines if line != 'rollback --help']

    def test_a_point_is_taken_before_anything_changes_and_learns_the_upgrade_failed(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=())
            self.fake_fp(home, self.CAPABLE)
            result = self.upgrade(home)       # the pull is made to fail
            self.assertEqual(result.returncode, 2, result.stderr)
            calls = self.calls(home)
            self.assertEqual(calls[0], 'rollback --take --best-effort', calls)
            self.assertEqual(calls[-1], "rollback --settle-failed the installer's upgrade in place did not finish", calls)

    def test_a_fatal_stop_after_the_point_tells_the_point_once(self):
        common = ROOT / 'shared' / 'lib' / 'common.sh'
        for stop, reason in (('die "the AI Gateway did not become healthy"', 'the AI Gateway did not become healthy'),
                             ('on_error 1405', 'the installer failed at line 1405')):
            with self.subTest(stop=stop), tempfile.TemporaryDirectory() as tmp:
                home = self.stack(tmp, files=())
                self.fake_fp(home, self.CAPABLE)
                result = subprocess.run(
                    ['bash', '-c', f'. "{common}"\n. "{EXISTING}"\n' + self.LOGS +
                     f'fp_take_rollback_point "{home}" || exit 9\n{stop}\necho not reached'],
                    capture_output=True, text=True)
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertNotIn('not reached', result.stdout)
                self.assertEqual(self.calls(home), ['rollback --take --best-effort', f'rollback --settle-failed {reason}'])
        # No point was taken: a fatal stop calls nothing.
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=())
            self.fake_fp(home, self.CAPABLE)
            result = subprocess.run(['bash', '-c', f'. "{common}"\n. "{EXISTING}"\ndie "stopped early"'],
                                    capture_output=True, text=True)
            self.assertEqual((result.returncode, self.calls(home)), (1, []))

    def test_an_elevated_upgrade_never_runs_the_owners_fp_as_root(self):
        common = ROOT / 'shared' / 'lib' / 'common.sh'
        # The upgrade believes it is root; the stack and its fp belong to an
        # ordinary account (the one running this test).
        as_root = 'id() { if [ "${1:-}" = "-u" ]; then echo 0; else command id "$@"; fi; }\n'
        no_switch = 'command() { case "${2:-}" in runuser|sudo) return 1;; esac; builtin command "$@"; }\n'
        switch = ('runuser() { echo "as $2" >> "$HOME_LOG"; shift 3; "$@"; }\n')
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=())
            self.fake_fp(home, self.CAPABLE)
            # No way to switch account: the owner's fp is not run at all.
            result = subprocess.run(
                ['bash', '-c', f'. "{common}"\n. "{EXISTING}"\n' + self.LOGS + as_root + no_switch +
                 f'rc=0; _fp_run_fp "{home}" "{home}/bin/fp" rollback --settle || rc=$?; echo "rc=$rc"'],
                capture_output=True, text=True)
            self.assertIn('rc=126', result.stdout, result.stderr)
            self.assertIn('is not run as root', result.stderr)
            self.assertEqual(self.calls(home), [])
            # The point is then not taken by that fp either: the upgrade says it keeps no way back.
            result = subprocess.run(
                ['bash', '-c', f'. "{common}"\n. "{EXISTING}"\n' + self.LOGS + as_root + no_switch +
                 f'fp_take_rollback_point "{home}"; echo "rc=$? fp=[$_FP_ROLLBACK_FP]"'],
                capture_output=True, text=True)
            self.assertIn('rc=0 fp=[]', result.stdout, result.stderr)
            self.assertEqual(self.calls(home), [])
            # With a way to switch, it runs as the account that owns the folder.
            log = Path(tmp) / 'switch.log'
            result = subprocess.run(
                ['bash', '-c', f'. "{common}"\n. "{EXISTING}"\n' + self.LOGS + as_root + switch +
                 f'HOME_LOG="{log}" _fp_run_fp "{home}" "{home}/bin/fp" rollback --settle; echo "rc=$?"'],
                capture_output=True, text=True)
            self.assertIn('rc=0', result.stdout, result.stderr)
            self.assertEqual(self.calls(home), ['rollback --settle'])
            import getpass
            self.assertEqual(log.read_text().strip(), f'as {getpass.getuser()}')
            # The caller itself may not run it after the owner could not.
            result = subprocess.run(
                ['bash', '-c', f'. "{common}"\n. "{EXISTING}"\n' + as_root +
                 f'_fp_root_may_run "{home}" "{home}/bin/fp" && echo may=0 || echo may=1; '
                 f'FP_LOCAL_FP_BINARY="{home}/bin/fp" _fp_root_may_run "{home}" "{home}/bin/fp" && echo own=0 || echo own=1'],
                capture_output=True, text=True)
            self.assertIn('may=1', result.stdout, result.stderr)
            self.assertIn('own=0', result.stdout, result.stderr)

    def test_a_point_that_cannot_be_taken_stops_the_upgrade_with_nothing_changed(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=())
            self.fake_fp(home, self.CAPABLE + 'case "$*" in *--take*) exit 1;; esac\n')
            before = (home / 'compose.yml').read_text()
            result = self.upgrade(home)
            self.assertEqual(result.returncode, 2, result.stderr)
            self.assertIn('nothing was changed', result.stderr)
            self.assertIn('FP_SKIP_ROLLBACK_POINT=1', result.stderr)
            self.assertNotIn('docker ', result.stderr)
            self.assertEqual((home / 'compose.yml').read_text(), before)
            self.assertNotIn('--settle', ' '.join(self.calls(home)))

    def test_an_fp_that_cannot_take_a_point_does_not_stop_the_upgrade(self):
        for body in ['exit 0\n', None]:      # an older fp, no fp at all
            with self.subTest(body=body), tempfile.TemporaryDirectory() as tmp:
                home = self.stack(tmp, files=())
                if body is not None: self.fake_fp(home, body)
                result = self.upgrade(home)
                self.assertIn('keeps no way back', result.stderr)
                self.assertIn('docker pull', result.stderr)     # it went on to the pull

    def test_the_operator_can_pass_the_point_over(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=())
            self.fake_fp(home, self.CAPABLE)
            result = self.upgrade(home, env='FP_SKIP_ROLLBACK_POINT=1')
            self.assertIn('keeps no way back', result.stderr)
            self.assertEqual(self.calls(home), [])

    def test_the_installers_own_fp_is_preferred_to_the_installed_one(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = self.stack(tmp, files=())
            self.fake_fp(home, 'exit 0\n')                      # installed: too old
            new = Path(tmp) / 'new-fp'
            new.write_text('#!/bin/sh\n' + self.CAPABLE)
            new.chmod(0o755)
            self.upgrade(home, env=f'FP_LOCAL_FP_BINARY="{new}"')
            self.assertIn('rollback --take --best-effort', self.calls(home))

    def test_the_upgrade_runs_the_three_steps_in_their_places(self):
        body = EXISTING.read_text().split('_fp_upgrade_fastpath_run() {', 1)[1]
        order = [body.index(mark) for mark in (
            'fp_take_rollback_point "$home" || return 2',               # the way back, first
            'fp_backup_before_database_move "$home" || return 2',       # before anything is changed
            'cp "${shared_dir}/compose.yml" "${home}/compose.yml"',
            "'^FP_GATEWAY_SECRET=.'",                                   # the gateway does not start without it
            'fp_check_second_database_move "$home" "$_fp_profiles" || return 2',
            '_FP_DB_MOVE_SINCE="$(date -u +%Y%m%dT%H%M%SZ)"',
            'docker compose $_fp_profiles up -d ) || return 2',         # the services start
            'fp_wait_database_move "$home"')]
        self.assertEqual(order, sorted(order))

    def test_published_bundles_include_the_complete_checker(self):
        guard = CHECK.read_text()
        for platform in ['linux', 'macos']:
            result = subprocess.run(['bash', str(ROOT / '.github/scripts/bundle.sh'), platform], capture_output=True, text=True, check=True)
            self.assertIn('shared/core-upgrade-preflight.sh', result.stdout)
            self.assertIn(guard, result.stdout)
            syntax = subprocess.run(['bash', '-n'], input=result.stdout, text=True, capture_output=True)
            self.assertEqual(syntax.returncode, 0, syntax.stderr)

    def test_entrypoints_do_not_fall_through_to_reinstall_after_upgrade_failure(self):
        for platform in ['linux', 'macos']:
            text = (ROOT / platform / 'install.sh').read_text()
            start = text.index('    if fp_try_upgrade_fastpath "$FP_HOME"; then')
            end = text.index('\n    # The fast-path fell through', start)
            block = text[start:end]
            script = 'fp_try_upgrade_fastpath() { return 2; }; die() { exit 42; };\n' + block + '\nexit 0'
            result = self.shell(script)
            self.assertEqual(result.returncode, 42, platform)

    # The outside assistant service is on by default. The upgrade migration
    # (fp_migrate_mcp_setting, run by fp_try_upgrade_fastpath) adds
    # FP_MCP_ENABLED=true when absent, keeps "mcp" in COMPOSE_PROFILES in
    # step with it, and leaves FP_MCP_ENABLED=false off.
    COMMON = ROOT / 'shared/lib/common.sh'

    def shell_with_common(self, script, env=None):
        prelude = f'. "{self.COMMON}"\n. "{EXISTING}"\n' + self.NO_DOCKER
        return subprocess.run(['bash', '-c', prelude + script], capture_output=True, text=True, env=env)

    def migrate(self, content):
        with tempfile.TemporaryDirectory() as tmp:
            env_file = Path(tmp) / '.env'
            env_file.write_bytes(content.encode())
            first = self.shell_with_common(f'fp_migrate_mcp_setting "{env_file}"')
            self.assertEqual(first.returncode, 0, first.stderr)
            after = env_file.read_bytes().decode()
            second = self.shell_with_common(f'fp_migrate_mcp_setting "{env_file}"')
            self.assertEqual(second.returncode, 0, second.stderr)
            self.assertEqual(env_file.read_bytes().decode(), after, 'a second run must change nothing')
            self.assertEqual(second.stderr, '', 'a second run must log nothing')
            return after, first.stderr

    @staticmethod
    def last(content, key):
        values = [l.rstrip('\r')[len(key) + 1:] for l in content.split('\n') if l.startswith(key + '=')]
        return values[-1] if values else None

    def test_mcp_absent_is_switched_on(self):
        after, log = self.migrate('FP_UID=1000\nCOMPOSE_PROFILES=copilot\nFP_MCP_TOKEN=abc\n')
        self.assertEqual(self.last(after, 'FP_MCP_ENABLED'), 'true')
        self.assertEqual(self.last(after, 'COMPOSE_PROFILES'), 'copilot,mcp')
        self.assertIn('added FP_MCP_ENABLED=true', log)
        self.assertIn('added mcp to COMPOSE_PROFILES', log)
        # No COMPOSE_PROFILES key and no final newline: both keys are added
        # on lines of their own.
        after, _ = self.migrate('FP_UID=1000')
        self.assertTrue(after.startswith('FP_UID=1000\n'), after)
        self.assertEqual(self.last(after, 'FP_MCP_ENABLED'), 'true')
        self.assertEqual(self.last(after, 'COMPOSE_PROFILES'), 'mcp')

    def test_mcp_false_stays_off_and_profile_is_removed(self):
        after, log = self.migrate('FP_MCP_ENABLED=false\nCOMPOSE_PROFILES="copilot, mcp,copilot"\nFP_UID=1000\n')
        self.assertEqual(self.last(after, 'FP_MCP_ENABLED'), 'false')
        self.assertEqual(self.last(after, 'COMPOSE_PROFILES'), 'copilot')
        self.assertEqual(after.count('FP_MCP_ENABLED='), 1)
        self.assertIn('removed mcp from COMPOSE_PROFILES', log)
        # Already off: nothing to do, nothing logged.
        after, log = self.migrate('FP_MCP_ENABLED=False\r\nCOMPOSE_PROFILES=copilot\r\n')
        self.assertEqual(after, 'FP_MCP_ENABLED=False\r\nCOMPOSE_PROFILES=copilot\r\n')
        self.assertEqual(log, '')

    def test_mcp_true_with_copilot_gets_both_profiles(self):
        after, _ = self.migrate('FP_MCP_ENABLED=true\r\nCOMPOSE_PROFILES=copilot\r\nCOMPOSE_PROFILES=copilot\r\n')
        self.assertEqual(self.last(after, 'COMPOSE_PROFILES'), 'copilot,mcp')
        self.assertEqual(after.count('COMPOSE_PROFILES=copilot,mcp'), 2, 'every COMPOSE_PROFILES line agrees')
        # Already in step: left exactly as it was.
        after, log = self.migrate('FP_MCP_ENABLED=true\nCOMPOSE_PROFILES=copilot, mcp\n')
        self.assertEqual(after, 'FP_MCP_ENABLED=true\nCOMPOSE_PROFILES=copilot, mcp\n')
        self.assertEqual(log, '')

    def run_fastpath(self, env_content, mcp_container_exists):
        """Runs the upgrade fast path with docker stubbed; returns (.env, docker calls)."""
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp) / 'stack'
            home.mkdir()
            (home / 'compose.yml').write_text('services: {}\n')
            (home / '.env').write_text(env_content)
            calls = Path(tmp) / 'docker-calls'
            ps_out = 'abc123' if mcp_container_exists else ''
            script = (
                f'REPO_ROOT="{ROOT}"; FP_INSTALL_ACTION=upgrade\n'
                f'docker() {{ echo "$*" >> "{calls}"; case "$1" in ps) echo "{ps_out}" ;; esac; return 0; }}\n'
                'fp_compose_pull_with_retry() { return 0; }\n'
                'fp_core_upgrade_preflight() { return 0; }\n'
                # Stops the fast path right after its `up -d`.
                'fp_wait_upgrade_container() { return 1; }\n'
                f'fp_try_upgrade_fastpath "{home}"; echo "rc=$?"\n')
            result = self.shell_with_common('set +e\n' + script)
            self.assertIn('rc=2', result.stdout, result.stderr)
            return (home / '.env').read_text(), calls.read_text() if calls.exists() else ''

    def test_upgrade_fastpath_starts_mcp_by_default(self):
        env, calls = self.run_fastpath('FP_COPILOT_ENABLED=true\nCOMPOSE_PROFILES=copilot\nFP_MCP_TOKEN=abc\n', False)
        self.assertEqual(self.last(env, 'FP_MCP_ENABLED'), 'true')
        self.assertEqual(self.last(env, 'COMPOSE_PROFILES'), 'copilot,mcp')
        self.assertIn('compose --profile ai --profile copilot --profile mcp up -d', calls)
        self.assertNotIn('rm -sf mcp', calls)

    def test_upgrade_fastpath_leaves_mcp_off_and_removes_it(self):
        env, calls = self.run_fastpath('FP_MCP_ENABLED=false\nCOMPOSE_PROFILES=mcp\nFP_MCP_TOKEN=abc\n', True)
        self.assertEqual(self.last(env, 'FP_MCP_ENABLED'), 'false')
        self.assertEqual(self.last(env, 'COMPOSE_PROFILES'), '')
        self.assertIn('compose --profile mcp rm -sf mcp', calls)
        self.assertIn('compose --profile ai up -d', calls)
        self.assertNotIn('--profile mcp up', calls)

    def test_install_writes_mcp_on_unless_turned_off(self):
        # The full install and a reinstall build COMPOSE_PROFILES here; a
        # reinstall seeds FP_MCP_ENABLED from the old .env first.
        prompts = ROOT / 'shared/lib/prompts.sh'
        for flag, copilot, want_flag, want_profiles in [
                ('', 'true', 'true', 'copilot,mcp'),
                ('true', 'false', 'true', 'mcp'),
                ('FALSE', 'true', 'false', 'copilot')]:
            with self.subTest(flag=flag, copilot=copilot):
                set_flag = f'FP_MCP_ENABLED={flag}; ' if flag else 'unset FP_MCP_ENABLED; '
                result = self.shell_with_common(
                    f'. "{prompts}"\n{set_flag}FP_COPILOT_ENABLED={copilot}; fp_refresh_compose_profiles; '
                    'echo "$FP_MCP_ENABLED $COMPOSE_PROFILES"')
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), f'{want_flag} {want_profiles}')
        for platform in ['linux', 'macos']:
            text = (ROOT / platform / 'install.sh').read_text()
            self.assertIn('FP_COPILOT_ENABLED FP_COPILOT_PORT FP_MCP_ENABLED', text,
                          f'{platform}: a reinstall must carry FP_MCP_ENABLED forward')
            self.assertIn('FP_MCP_ENABLED=${FP_MCP_ENABLED}', text, f'{platform}: .env must record the setting')

if __name__ == '__main__': unittest.main()
