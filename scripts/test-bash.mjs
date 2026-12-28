import { spawnSync } from 'node:child_process'
import path from 'node:path'

export function findTestBash() {
  const windowsCandidates = []
  if (process.platform === 'win32') {
    // Prefer Git for Windows to the Windows Subsystem for Linux launcher.
    const git = spawnSync('git', ['--exec-path'], { encoding: 'utf8' })
    if (git.status === 0 && git.stdout.trim()) {
      windowsCandidates.push(path.resolve(git.stdout.trim(), '..', '..', '..', 'bin', 'bash.exe'))
    }
    if (process.env.ProgramFiles) {
      windowsCandidates.push(path.join(process.env.ProgramFiles, 'Git', 'bin', 'bash.exe'))
    }
  }
  for (const candidate of [process.env.AIFAR_TEST_BASH, ...windowsCandidates, 'bash']) {
    if (candidate && spawnSync(candidate, ['--version'], { stdio: 'ignore', timeout: 5000 }).status === 0) {
      return candidate
    }
  }
  throw new Error('Bash is required for script tests. Install Bash (Git for Windows on Windows) or set AIFAR_TEST_BASH.')
}
