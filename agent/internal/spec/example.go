package spec

// GoodSpec is a complete spec for a one-line format of five positive
// integers up to 10^6 (the contest's first problem). It documents the shape a
// spec.py takes and drives the fuzz and pipeline tests.
const GoodSpec = `import speclib
from speclib import Gen

LIM = 10**6
PROFILES = ["boundary_min", "boundary_max", "degenerate", "tiny", "small", "random", "max_size"]


def validate(data):
    def body(r):
        r.read_ints(5, 1, LIM, "value")
        r.read_eof()
    return speclib.validate_with(body, data)


def generate(seed, profile):
    g = Gen(seed, profile)
    if profile == "boundary_min":
        v = [1, 1, 1, 1, 1]
        v[seed % 5] = 2
    elif profile == "boundary_max":
        v = [LIM] * 5
        v[seed % 5] = LIM - 1
    elif profile == "degenerate":
        k = g.randint(1, 5)
        v = [k] * 5
    elif profile == "tiny":
        v = [g.randint(1, 3) for _ in range(5)]
    elif profile == "small":
        v = [g.randint(1, 30) for _ in range(5)]
    elif profile == "random":
        v = [g.randint(1, LIM) for _ in range(5)]
    else:
        v = [g.randint(LIM - 10, LIM) for _ in range(5)]
    g.line(*v)
    return g.bytes()


if __name__ == "__main__":
    speclib.cli(validate, generate, PROFILES)
`
