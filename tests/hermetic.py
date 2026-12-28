import os

# A test may run inside a Claude or Pantogram session; the child under test must not inherit that session's identity or routing.
SESSION_PREFIXES = ('ANTHROPIC_', 'CLAUDE_', 'PANTOGRAM_', 'CMUX_', 'cmux_')


def hermetic_env(**overrides):
    env = {key: value for key, value in os.environ.items() if not key.startswith(SESSION_PREFIXES)}
    env.update(overrides)
    return env
