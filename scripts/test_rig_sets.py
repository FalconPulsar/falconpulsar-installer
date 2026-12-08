#!/usr/bin/env python3
"""The rollback rig builds every release its chains ask for, and refuses the rest.

`rig.sh up` once stopped building three of the test releases that chains.sh
releases, so `rig.sh run chain1` ran to the end and reported failures that said
nothing about fp. These hold the two lists together, and check that a chain the
rig holds no releases for is refused before it starts.

No Docker: `docker` is a script here that records what it was asked.
"""
from pathlib import Path
import os
import re
import stat
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
RIG = ROOT / 'scripts/rollback-rig'
RIG_SH = (RIG / 'rig.sh').read_text()
COPIED = {'set-a', 'set-b'}  # images.sh copies these from the registry of record

FAKE_DOCKER = r'''#!/bin/bash
echo "$*" >> "$FAKE_LOG"
if [ "$1" = exec ] && [ "$3" = cat ] && [ "$4" = /rig/era ]; then
    [ -n "${FAKE_ERA:-}" ] || exit 1
    echo "$FAKE_ERA"
fi
exit 0
'''


def released(script):
    return set(re.findall(r'^\s*release ([a-z0-9-]+)', (RIG / script).read_text(), re.M))


def built(builder):
    return set(re.findall(r'^\s*' + builder + r' ([a-z0-9-]+) ', RIG_SH, re.M))


class RigSets(unittest.TestCase):
    def test_files_chains_release_only_what_up_builds(self):
        self.assertEqual(released('chains.sh') - COPIED - built('build_set'), set())

    def test_database_chains_release_only_what_up_builds(self):
        for script in ('chains-db.sh', 'chains-real.sh'):
            self.assertEqual(released(script) - COPIED - built('build_set_db'), set(), script)

    def test_every_chain_is_dispatched_by_name(self):
        for script, era in (('chains.sh', 'files'), ('chains-db.sh', 'db')):
            text = (RIG / script).read_text()
            chains = set(re.findall(r'^(chain\d|control|move|db|installer|second)\(\)', text, re.M))
            self.assertTrue(chains, script)
            for chain in chains:
                arm = r'^\s*(?:[a-z0-9]+\|)*' + chain + r'(?:\|[a-z0-9]+)*\) need_era ' + era + ' '
                self.assertTrue(re.search(arm, RIG_SH, re.M), f'{chain} is not run by rig.sh for {era}')


class RigRun(unittest.TestCase):
    def run_rig(self, era, *args):
        with tempfile.TemporaryDirectory() as tmp:
            fake = Path(tmp) / 'docker'
            fake.write_text(FAKE_DOCKER)
            fake.chmod(fake.stat().st_mode | stat.S_IEXEC)
            log = Path(tmp) / 'log'
            log.write_text('')
            env = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}", FAKE_LOG=str(log),
                       FAKE_ERA=era, RIG_WORK=tmp, RIG_NAME='rig-under-test')
            proc = subprocess.run(['bash', str(RIG / 'rig.sh'), *args], env=env,
                                  capture_output=True, text=True)
            return proc, log.read_text()

    def test_a_files_chain_on_a_database_rig_is_refused(self):
        proc, log = self.run_rig('db', 'run', 'chain1')
        self.assertEqual(proc.returncode, 2)
        self.assertIn('RIG_ERA=files', proc.stderr)
        self.assertNotIn('chains.sh', log)

    def test_a_database_chain_on_a_files_rig_is_refused(self):
        proc, log = self.run_rig('files', 'run', 'db')
        self.assertEqual(proc.returncode, 2)
        self.assertIn('RIG_ERA=db', proc.stderr)
        self.assertNotIn('chains-db.sh', log)

    def test_a_rig_with_no_era_is_refused(self):
        proc, log = self.run_rig('', 'run', 'db')
        self.assertEqual(proc.returncode, 2)
        self.assertNotIn('chains-db.sh', log)

    def test_the_matching_rig_runs_the_chain(self):
        proc, log = self.run_rig('files', 'run', 'chain1')
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn('exec rig-under-test bash /rig/chains.sh chain1', log)
        proc, log = self.run_rig('db', 'run', 'db')
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn('exec rig-under-test bash /rig/chains-db.sh db', log)

    def test_an_unknown_chain_runs_nothing(self):
        proc, log = self.run_rig('db', 'run', 'no-such-chain')
        self.assertEqual(proc.returncode, 2)
        self.assertNotIn('chains', log)


if __name__ == '__main__':
    unittest.main()
