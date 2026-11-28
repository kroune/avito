"""speclib: the harness-owned half of a task spec.

A task spec (spec.py, written by the model) imports this module and defines

    PROFILES = [...]                      # ordered generator profiles
    def validate(data: bytes) -> (bool, str)
    def generate(seed: int, profile: str) -> bytes

and ends with

    if __name__ == "__main__":
        speclib.cli(validate, generate, PROFILES)

Reader implements the judge's byte rules as measured on the real validator;
Gen is a seeded random source with canonical writers. Nothing here knows the
statement: ranges, counts and promises come from spec.py.

Byte rules of the judge (measured, identical across tasks):
  rejected: UTF-8 BOM, NUL, any non-ASCII byte, a lone CR, a plus sign on a
            number, a blank line before or between content lines, tokens on
            the wrong line, extra tokens or extra lines, runs of blanks of
            about a megabyte;
  accepted: CRLF line ends, several spaces or tabs between tokens, leading or
            trailing blanks on a line, a missing or doubled final newline,
            whitespace-only lines after the last content line, leading zeros.
"""
import random
import re
import sys

if hasattr(sys, "set_int_max_str_digits"):
    sys.set_int_max_str_digits(0)

__all__ = ["Fail", "Reader", "Gen", "validate_with", "cli", "MAX_BLANK_RUN"]

# A run of blanks longer than this on one line is rejected. The judge accepts
# a 100 KB padded file and rejects a 1 MiB run of spaces; no honest input
# needs more than a few blanks between two tokens.
MAX_BLANK_RUN = 4096

_BLANKS = re.compile(r"[ \t]+")
_LONG_BLANK_RUN = re.compile(r"[ \t]{%d,}" % (MAX_BLANK_RUN + 1))
_CONTROL = re.compile(r"[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]")


class Fail(Exception):
    """A constraint violation. str(e) is the reason the harness reports."""


class Reader(object):
    """Strict line-structured reader over the bytes of one input file.

    Construction applies the byte rules and splits the file into content
    lines. Reading is positional: read_int and read_token consume the next
    token of the current line, read_eoln moves to the next line and fails on
    leftover tokens, read_eof fails on leftover lines. A token requested past
    the end of a line is a failure: the judge rejects tokens on the wrong line.
    """

    def __init__(self, data):
        if isinstance(data, str):
            data = data.encode("ascii", "surrogateescape")
        if not data:
            raise Fail("empty input")
        if data.startswith(b"\xef\xbb\xbf"):
            raise Fail("UTF-8 BOM at the start of the file")
        if b"\x00" in data:
            raise Fail("NUL byte in the input")
        if not data.isascii():
            raise Fail("non-ASCII byte in the input")
        text = data.decode("ascii")
        text = text.replace("\r\n", "\n")
        if "\r" in text:
            raise Fail("lone CR (carriage return without a newline)")
        m = _CONTROL.search(text)
        if m:
            raise Fail("control byte 0x%02x in the input" % ord(m.group(0)))
        raw = text.split("\n")
        while raw and raw[-1].strip(" \t") == "":
            raw.pop()
        if not raw:
            raise Fail("input holds no tokens")
        for k, ln in enumerate(raw):
            if ln.strip(" \t") == "":
                raise Fail("blank line %d before the end of the content" % (k + 1))
            if _LONG_BLANK_RUN.search(ln):
                raise Fail("line %d holds a run of more than %d blanks" % (k + 1, MAX_BLANK_RUN))
        self._raw = raw
        self._li = 0
        self._row = None
        self._ti = 0

    # -- position ---------------------------------------------------------

    @property
    def line_no(self):
        """1-based number of the current line."""
        return self._li + 1

    @property
    def lines_total(self):
        return len(self._raw)

    def at_eof(self):
        """True when every content line has been consumed."""
        return self._li >= len(self._raw)

    def _tokens(self):
        if self._row is None:
            self._row = _BLANKS.split(self._raw[self._li].strip(" \t"))
        return self._row

    def _next(self, name):
        if self._li >= len(self._raw):
            raise Fail("expected %s on line %d, found end of file" % (name, self._li + 1))
        row = self._tokens()
        if self._ti >= len(row):
            raise Fail("expected %s on line %d, found end of line (%d token%s there)"
                       % (name, self._li + 1, len(row), "" if len(row) == 1 else "s"))
        tok = row[self._ti]
        self._ti += 1
        return tok

    # -- tokens -----------------------------------------------------------

    def read_token(self, pattern=None, name="token", maxlen=None):
        """Next token of the current line; pattern is a regex it must fully match."""
        tok = self._next(name)
        if maxlen is not None and len(tok) > maxlen:
            raise Fail("%s on line %d is %d characters long, at most %d allowed"
                       % (name, self._li + 1, len(tok), maxlen))
        if pattern is not None and re.fullmatch(pattern, tok) is None:
            raise Fail("%s %s on line %d does not match %s" % (name, _clip(tok), self._li + 1, pattern))
        return tok

    def read_int(self, lo=None, hi=None, name="integer"):
        """Next token as an integer in [lo, hi]. Leading zeros pass, '+' fails."""
        tok = self._next(name)
        if tok[0] == "+":
            raise Fail("%s %s on line %d has a plus sign" % (name, _clip(tok), self._li + 1))
        body = tok[1:] if tok[0] == "-" else tok
        if not body or not body.isdigit():
            raise Fail("%s %s on line %d is not an integer" % (name, _clip(tok), self._li + 1))
        bound = max(abs(lo) if lo is not None else 0, abs(hi) if hi is not None else 0)
        # Measured on the real judge: leading zeros are accepted, but a token
        # longer than the bound's digit count is rejected even when its value
        # fits (16 zero-padded digits against a 10^9 bound: "Некорректный
        # тест"). Count the raw digits, not the stripped ones.
        if (lo is not None or hi is not None) and len(body) > len(str(bound)):
            raise Fail("%s %s on line %d has %d digits, at most %d allowed by the range [%s, %s]"
                       % (name, _clip(tok), self._li + 1, len(body), len(str(bound)), lo, hi))
        v = int(body.lstrip("0") or "0")
        if tok[0] == "-":
            v = -v
        if lo is not None and v < lo:
            raise Fail("%s %d on line %d is below %d" % (name, v, self._li + 1, lo))
        if hi is not None and v > hi:
            raise Fail("%s %d on line %d is above %d" % (name, v, self._li + 1, hi))
        return v

    def read_ints(self, n, lo=None, hi=None, name="integer"):
        """Exactly n integers on the current line, then the end of that line."""
        out = [self.read_int(lo, hi, name) for _ in range(n)]
        self.read_eoln()
        return out

    def read_line(self, pattern=None, name="line", maxlen=None):
        """The whole current line (blanks at both ends stripped) and advance."""
        if self._li >= len(self._raw):
            raise Fail("expected %s on line %d, found end of file" % (name, self._li + 1))
        if self._ti != 0:
            raise Fail("read_line on line %d after %d tokens were already read" % (self._li + 1, self._ti))
        ln = self._raw[self._li].strip(" \t")
        if maxlen is not None and len(ln) > maxlen:
            raise Fail("%s %d is %d characters long, at most %d allowed" % (name, self._li + 1, len(ln), maxlen))
        if pattern is not None and re.fullmatch(pattern, ln) is None:
            raise Fail("%s %d %s does not match %s" % (name, self._li + 1, _clip(ln), pattern))
        self._advance()
        return ln

    def read_eoln(self):
        """The current line must have no further tokens; move to the next."""
        if self._li >= len(self._raw):
            raise Fail("expected end of line %d, found end of file" % (self._li + 1))
        row = self._tokens()
        if self._ti < len(row):
            raise Fail("extra token %s on line %d (%d token%s expected)"
                       % (_clip(row[self._ti]), self._li + 1, self._ti, "" if self._ti == 1 else "s"))
        self._advance()

    def read_eof(self):
        """No content may remain: the input ends exactly after the last token."""
        if self._li >= len(self._raw):
            return
        row = self._tokens()
        if self._ti == 0:
            # Nothing was read from this line: it is itself extra.
            first = self._li
        else:
            if self._ti < len(row):
                raise Fail("extra token %s on line %d after the expected end of the input"
                           % (_clip(row[self._ti]), self._li + 1))
            first = self._li + 1
        extra = len(self._raw) - first
        if extra > 0:
            raise Fail("%d extra line%s after the expected end of the input (line %d: %s)"
                       % (extra, "" if extra == 1 else "s", first + 1, _clip(self._raw[first].strip(" \t"))))

    def _advance(self):
        self._li += 1
        self._ti = 0
        self._row = None

    # -- assertions ---------------------------------------------------------

    def ensure(self, cond, reason):
        """Raise Fail(reason) unless cond holds; for promises of the statement."""
        if not cond:
            raise Fail(reason)


def validate_with(body, data):
    """Run body(Reader(data)) and fold the outcome into (ok, reason).

    A Fail from the reader or from body is a rejection with its message; any
    other exception propagates, which the harness counts as a bug of spec.py.
    """
    try:
        r = Reader(data)
        body(r)
    except Fail as e:
        return False, str(e)
    return True, "ok"


class Gen(object):
    """Seeded random source plus canonical writers.

    Every write goes through line(); bytes() renders the lines with one space
    between tokens, one newline per line and exactly one final newline, which
    is the only shape the gate accepts from a generator.
    """

    def __init__(self, seed, profile=None):
        self.seed = seed
        self.profile = profile
        self.rng = random.Random(seed)
        self._lines = []

    # randomness
    def randint(self, lo, hi):
        return self.rng.randint(lo, hi)

    def random(self):
        return self.rng.random()

    def choice(self, seq):
        return self.rng.choice(seq)

    def shuffle(self, seq):
        self.rng.shuffle(seq)
        return seq

    def sample(self, population, k):
        return self.rng.sample(population, k)

    def distinct_ints(self, k, lo, hi):
        """k distinct integers in [lo, hi], in random order."""
        if k > hi - lo + 1:
            raise ValueError("cannot draw %d distinct values from [%d, %d]" % (k, lo, hi))
        if k * 2 >= hi - lo + 1:
            vals = list(range(lo, hi + 1))
            self.rng.shuffle(vals)
            return vals[:k]
        seen = set()
        while len(seen) < k:
            seen.add(self.rng.randint(lo, hi))
        vals = list(seen)
        self.rng.shuffle(vals)
        return vals

    def permutation(self, n, base=1):
        vals = list(range(base, base + n))
        self.rng.shuffle(vals)
        return vals

    def big_int(self, digits):
        """A random non-negative integer with exactly that many digits, as str."""
        if digits <= 0:
            return "0"
        if digits == 1:
            return str(self.rng.randint(0, 9))
        return str(self.rng.randint(1, 9)) + "".join(str(self.rng.randint(0, 9)) for _ in range(digits - 1))

    def word(self, length, alphabet="abcdefghijklmnopqrstuvwxyz"):
        return "".join(self.rng.choice(alphabet) for _ in range(length))

    def tree(self, n, base=1):
        """n-1 edges of a random labelled tree on vertices base..base+n-1."""
        edges = []
        for v in range(1, n):
            u = self.rng.randint(0, v - 1)
            edges.append((base + u, base + v))
        return edges

    def connected_graph(self, n, m, base=1, multi=True):
        """m edges, no self-loops, connected; multi-edges allowed when multi."""
        if m < n - 1:
            raise ValueError("a connected graph on %d vertices needs at least %d edges" % (n, n - 1))
        edges = self.tree(n, base)
        seen = set((min(a, b), max(a, b)) for a, b in edges)
        while len(edges) < m:
            a = self.rng.randint(base, base + n - 1)
            b = self.rng.randint(base, base + n - 1)
            if a == b:
                continue
            key = (min(a, b), max(a, b))
            if not multi and key in seen:
                if len(seen) >= n * (n - 1) // 2:
                    raise ValueError("no room for %d distinct edges on %d vertices" % (m, n))
                continue
            seen.add(key)
            edges.append((a, b))
        for i in range(len(edges)):
            if self.rng.random() < 0.5:
                edges[i] = (edges[i][1], edges[i][0])
        return edges

    # writers
    def line(self, *tokens):
        """One line: the tokens joined by single spaces."""
        if len(tokens) == 1 and isinstance(tokens[0], (list, tuple)):
            tokens = tokens[0]
        self._lines.append(" ".join(str(t) for t in tokens))
        return self

    def lines(self, rows):
        for row in rows:
            self.line(*row) if isinstance(row, (list, tuple)) else self.line(row)
        return self

    def bytes(self):
        out = "\n".join(self._lines)
        if not out.isascii():
            raise ValueError("generator produced a non-ASCII byte")
        return (out + "\n").encode("ascii")

    def __bytes__(self):
        return self.bytes()


def _clip(s, n=40):
    s = str(s)
    if len(s) <= n:
        return repr(s)
    return repr(s[:n] + "...")


def _usage():
    sys.stderr.write("usage: spec.py validate <file> | spec.py <file> | spec.py gen <seed> <profile> | spec.py profiles\n")
    sys.exit(2)


def cli(validate, generate, profiles, argv=None):
    """Command-line entry point shared by every spec.py.

    validate <file>  exit 0 and print ok, or exit 1 and print the reason
    <file>           the same (shorthand)
    gen SEED PROFILE write one input to stdout
    profiles         print the profile names, one per line
    Exit 2 is reserved for a bug of the spec itself or a usage error.
    """
    argv = sys.argv[1:] if argv is None else argv
    if not argv:
        _usage()
    cmd = argv[0]
    if cmd == "profiles":
        for p in profiles:
            sys.stdout.write(p + "\n")
        return
    if cmd == "gen":
        if len(argv) != 3:
            _usage()
        try:
            seed = int(argv[1])
        except ValueError:
            _usage()
        profile = argv[2]
        if profile not in profiles:
            sys.stderr.write("unknown profile %r, known: %s\n" % (profile, ", ".join(profiles)))
            sys.exit(2)
        data = generate(seed, profile)
        if isinstance(data, Gen):
            data = data.bytes()
        elif isinstance(data, str):
            data = data.encode("ascii")
        if not isinstance(data, (bytes, bytearray)):
            sys.stderr.write("generate returned %s, expected bytes\n" % type(data).__name__)
            sys.exit(2)
        sys.stdout.buffer.write(data)
        sys.stdout.flush()
        return
    if cmd == "validate":
        if len(argv) != 2:
            _usage()
        path = argv[1]
    else:
        if len(argv) != 1:
            _usage()
        path = cmd
    with open(path, "rb") as f:
        data = f.read()
    res = validate(data)
    if not (isinstance(res, tuple) and len(res) == 2):
        sys.stderr.write("validate returned %r, expected (ok, reason)\n" % (res,))
        sys.exit(2)
    ok, reason = res
    sys.stdout.write((reason or ("ok" if ok else "rejected")).rstrip("\n") + "\n")
    sys.exit(0 if ok else 1)
