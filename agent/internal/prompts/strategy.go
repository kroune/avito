// Package prompts builds the text layer of the countertest agent: the stable
// system prompt, the per-work-unit attack prompt, the message that reports a
// round of local verification, and the recovery hint for a broken tool block.
//
// Everything here is pure string building over model types. No builder touches
// the filesystem, no builder panics on a zero value, and no builder needs a
// template engine, so the text can be inspected and asserted in tests.
package prompts

import "strings"

// ArtifactKind says how a strategy encodes its countertest.
type ArtifactKind string

const (
	// ArtifactGenerator is a Python program that prints one input to stdout.
	ArtifactGenerator ArtifactKind = "generator"
	// ArtifactCase is a single literal input file, used byte for byte.
	ArtifactCase ArtifactKind = "case"
)

// Strategy is one way of producing a countertest. It is plain data so the
// router can rank strategies without knowing how they are implemented.
type Strategy struct {
	// Name is the stable id used in Candidate.Strategy and in logs.
	Name string
	// Kind tells the pipeline how to execute the artifact.
	Kind ArtifactKind
	// Title is a short human label for logs and reports.
	Title string
	// WhenToUse is one line the router and the model use to pick this strategy.
	WhenToUse string
	// Instructions is the detailed guidance appended to the attack prompt.
	Instructions string
}

// catalog is the ordered strategy list. Order is a weak default preference:
// cheap, sharply targeted strategies come before brute force.
var catalog = []Strategy{
	{
		Name:      "gen_boundary",
		Kind:      ArtifactGenerator,
		Title:     "Boundary and off-by-one cases",
		WhenToUse: "The source shows a suspicious loop bound, a special branch, or an unguarded minimum size: n=1, k=0, duplicates, the -1 answer.",
		Instructions: `Target the exact edge of every range the source touches. For each loop bound you distrust, compute the value that makes it degenerate:
- n at its minimum allowed value (usually 1) and at maximum minus one.
- k, m, q, t at 0 and at 1 where the statement allows it, and at exactly the number of available items: no room to spare, nothing left over.
- the first and the last element of every array and string; the single element; the empty prefix and the empty suffix.
- values equal to each other: all identical, two distinct values, already sorted, exactly reversed, duplicates only at the ends.
- the branch that prints -1, "impossible", 0 or an empty line. Force it with an input whose answer has that shape, and separately with one that misses it by a single unit.
- divisors and moduli that the input supplies: put 0 or 1 there when the constraints allow it.
Keep the input small, 1 to 50 elements and coordinates within a few units, so one careful look at the outputs tells you which bound is wrong. Print exactly one input per invocation and nothing else on stdout.`,
	},
	{
		Name:      "gen_extremes",
		Kind:      ArtifactGenerator,
		Title:     "Constraint extremes, overflow and degenerate sizes",
		WhenToUse: "The source uses fixed-width integers, fixed-size buffers or comparisons on values that can be huge: push n and every magnitude to the stated maximum.",
		Instructions: `Push every quantity to the maximum the statement allows, one axis at a time and then all axes at once:
- n, m, q at their maximum; every string length at its maximum.
- coordinates, weights, costs and times at their maximum positive value, and at their minimum, including negative values when the statement permits them and 0 when it does not forbid it.
- sums: pick n and the value cap so that the answer and the intermediate sums exceed 2^31-1 (for example n = 200000 with values up to 10^5). A 32-bit accumulator, a cast to int, or a signed/unsigned mismatch then produces a visibly wrong number rather than an argument.
- products and counters that exceed 2^63 where the statement allows it, plus the case where the final answer fits but an intermediate product does not.
- the degenerate extremes: a single element, a single edge, a 1x1 grid, a length-1 string, an empty multiset if the format permits it.
- values that sit exactly on a promise boundary, such as a checksum of 0, a bounding box of zero width, or every element equal to the maximum.
- the largest fully random input the constraints allow, as one seed after the structured ones: a hash with a small or single modulus or a birthday-sized set only shows at maximal size with random content. The judge runs Python with PYTHONINTMAXSTRDIGITS=0, so a number above 4300 digits is parsed fine there: it is never a bug by itself.
If the target uses int, long long, MOD arithmetic or bit masks, put the overflow into the input instead of reasoning about whether it happens. Several separate invocations that each isolate one axis beat one input where everything is maximal.`,
	},
	{
		Name:      "gen_families",
		Kind:      ArtifactGenerator,
		Title:     "Randomised structured families",
		WhenToUse: "There is no sharp suspicion yet, or the suspicion is about a comparison or tie-break: sample shapes from a grammar of the input format with tiny numbers.",
		Instructions: `Build a seeded random generator over a grammar of the input format: first pick the shape (which of the statement's cases apply), then the size, then the payload. Keep the numbers tiny, values in 0..3 or 1..5, coordinates inside a 4x4 box, weights in 1..2, so the reference and the target disagree on the first sample instead of only on huge inputs.
- honour every promise in the statement: distinctness, sortedness, connectivity, "exactly one solution exists", a bound on the sum of sizes. A violated promise makes the reference fail and the attempt worthless.
- read an optional integer seed from sys.argv[1] and default to 0. Each invocation must print exactly one input derived from that seed, so consecutive attempts explore different samples.
- concentrate the sample: if you suspect the shape with a repeated value, or with k larger than half of n, print that shape most of the time rather than a uniform average of the space.
- print nothing but the input on stdout. Debug lines go to stderr, which the harness shows you.
When the reference disagrees on a random sample, shrink it by hand to the smallest input that still disagrees, then hard-code that input as a literal case on the next turn.`,
	},
	{
		Name:      "gen_exhaustive_small",
		Kind:      ArtifactGenerator,
		Title:     "Exhaustive search over a tiny domain",
		WhenToUse: "The problem has a small combinatorial core and a large surface: enumerate every admissible input of a tiny bound inside the generator and let the harness walk through them.",
		Instructions: `Enumerate the domain instead of guessing. Inside the generator build a deterministic list of all admissible inputs up to a tiny bound, then print the element at index seed % len(list), where the seed comes from sys.argv[1] and defaults to 0. The harness advances the seed between attempts, so consecutive attempts cover different points.
Domains that stay affordable:
- n in 1..5 with values in 0..3; arrays of length n over a 2-symbol alphabet.
- permutations of up to 5 elements, and all distinct-value arrays of length n drawn from 1..n.
- graphs on up to 4 vertices: all subsets of the 6 possible undirected edges, 64 points.
- trees on up to 4 vertices via Pruefer sequences; rooted at every vertex.
- k in 0..n, and every interval boundary for problems about segments.
Keep the list under a few thousand points, keep generation well under a second, filter it with the statement's promises, and keep the order stable so that index i always means the same input. Print the list length and the printed index on stderr for your own diagnostics. If the harness reports that the reference and the target agree everywhere, the bug needs a larger domain or another strategy.`,
	},
	{
		Name:      "gen_tl_worstcase",
		Kind:      ArtifactGenerator,
		Title:     "Worst case for time",
		WhenToUse: "The target is correct but slow: a nested loop, a map lookup per element, an un-memoised recursion. Aim above the 4 s kill threshold with the largest legal input.",
		Instructions: `The judge kills a solution at 4000 ms of CPU. The intended limit is 2000 ms, so anything past 4 s is a clean time-limit failure and anything past 2 s already looks wrong. Build the input that maximises the number of elementary operations the target performs on the path that is slowest for it.
- read the target and find its nesting: O(n^2) over n, a sort inside a loop, a linear scan per query, a map or set lookup per element, string building in a loop, recursion without memoisation, a BFS restarted from every vertex.
- use the maximum n the statement allows and shape the payload so the slow branch is the one taken: all elements equal to make a hash container degenerate, sorted input for a naive quicksort, one long chain instead of a star for a rescanning traversal, one long string for a quadratic scan, maximum degree against a per-edge scan.
- a compiled C++ target needs a much larger input than Python to reach the same CPU time. Choose the largest n that still fits 256 MiB: a vector of 4e6 ints is 16 MiB and fine, an adjacency matrix over 2e4 vertices is 1.6 GiB and is invalid.
- packing many independent cases into one file is allowed only when the statement's format has a leading case count and a stated bound on the total size. Otherwise print a single maximum-size case. Never exceed a stated input size limit.
The reference solution must also finish well under 4 s on this input; if the harness reports the reference slow or out of memory, scale the input down and keep the shape.`,
	},
	{
		Name:      "case_handcrafted",
		Kind:      ArtifactCase,
		Title:     "Hand-written literal input",
		WhenToUse: "You already know the exact object that breaks the bug, or the bug is precision, geometry or format sensitive and a generator would only add noise.",
		Instructions: `Write the input file directly, as the literal text both solutions will read. This is the right choice when the counterexample is one object you can reason about:
- floating-point values on the wrong side of a comparison (0.1 + 0.2 style sums, a hypotenuse that is an exact integer, a ratio at the rounding boundary), with 15 significant digits and no more.
- degenerate geometry: three collinear points, two segments touching at one endpoint, a polygon of zero area, a duplicate vertex, a query point on the boundary.
- a specific permutation, a specific edge set, a specific string that defeats a greedy tie-break.
- a format edge the source mishandles: a single line, a trailing value on the last line, a count of 0 or 1.
Derive the numbers from the bug and say in your notes which line of the target they break. Byte discipline: one space between numbers that share a line, one number per line where the format says so, no leading or trailing spaces, no tabs, no aligned columns, no empty lines, plain ASCII, decimal integers without leading zeros and without a plus sign, exactly one newline after the last token. Respect the constraints exactly: never exceed the maximum size and never break a promise the statement makes.`,
	},
}

// Strategies returns a copy of the catalog in default preference order.
func Strategies() []Strategy {
	out := make([]Strategy, len(catalog))
	copy(out, catalog)
	return out
}

// Lookup finds a strategy by its stable name. The comparison ignores case and
// surrounding spaces so that a model quoting the id still resolves.
func Lookup(name string) (Strategy, bool) {
	want := strings.ToLower(strings.TrimSpace(name))
	for _, s := range catalog {
		if s.Name == want {
			return s, true
		}
	}
	return Strategy{}, false
}
