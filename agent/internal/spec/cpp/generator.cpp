#include "vendor/jngen.h"
#undef ensure

#include "io.hpp"

#include <algorithm>
#include <array>
#include <cctype>
#include <cstdint>
#include <iostream>
#include <limits>
#include <sstream>
#include <string>
#include <vector>

namespace {

constexpr int maxGenerationAttempts = 64;
constexpr std::streamoff maxGeneratedBytes = 16 * 1024 * 1024;
constexpr uint64_t signBit = uint64_t{1} << 63;

// Ordered unsigned mapping makes the full int64 domain representable without
// evaluating a single overflowing signed subtraction.
uint64_t ordered(long long value) {
    return static_cast<uint64_t>(value) ^ signBit;
}

long long fromOrdered(uint64_t value) {
    if (value <= static_cast<uint64_t>(std::numeric_limits<long long>::max())) {
        return std::numeric_limits<long long>::min() + static_cast<long long>(value);
    }
    return static_cast<long long>(value - signBit);
}

uint64_t randomWidth(uint64_t width) {
    if (width == 0) { // 2^64 possible values: the complete int64 range.
        return jngen::rnd.next64();
    }
    // Rejection threshold is 2^64 mod width. It terminates with probability
    // at least 1/2 per draw and avoids modulo bias.
    const uint64_t threshold = (uint64_t{0} - width) % width;
    uint64_t value = 0;
    do {
        value = jngen::rnd.next64();
    } while (value < threshold);
    return value % width;
}

long long boundedRandom(long long lo, long long hi, const std::string& name) {
    if (lo > hi) {
        throw SpecError(name + ": empty integer range");
    }
    const uint64_t first = ordered(lo);
    const uint64_t width = ordered(hi) - first + 1;
    long long value = fromOrdered(first + randomWidth(width));
    if (value < lo || value > hi) { // Defensive contract check before output.
        throw SpecError(name + ": internal bounded generator escaped its range");
    }
    return value;
}

long long cappedUpper(long long lo, long long hi, uint64_t cap) {
    uint64_t first = ordered(lo);
    uint64_t delta = std::min(ordered(hi) - first, cap);
    return fromOrdered(first + delta);
}

long long midpoint(long long lo, long long hi) {
    uint64_t first = ordered(lo);
    return fromOrdered(first + (ordered(hi) - first) / 2);
}

class GeneratorIO final : public IO {
public:
    GeneratorIO(std::ostream& out, Seed seed, const std::string& profile)
        : IO(true, seed, profile), out_(out) {
        // jngen's seed_seq accepts multiple words. Include both halves and a
        // SplitMix64 diffusion instead of folding distinct 64-bit seeds into
        // the same 32-bit state.
        uint64_t z = seed + 0x9e3779b97f4a7c15ULL;
        z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9ULL;
        z = (z ^ (z >> 27)) * 0x94d049bb133111ebULL;
        z ^= z >> 31;
        std::vector<uint32_t> state = {
            static_cast<uint32_t>(seed), static_cast<uint32_t>(seed >> 32),
            static_cast<uint32_t>(z), static_cast<uint32_t>(z >> 32)};
        jngen::rnd.seed(state);
        token_offset_ = static_cast<unsigned long long>(jngen::rnd.next(1000000));
    }

    long long integer(long long lo, long long hi, const std::string& name) override {
        trace(name, lo, hi);
        long long value = pickInteger(lo, hi, name);
        if (value < lo || value > hi) {
            throw SpecError(name + ": generated integer escaped its range");
        }
        write_integer(value);
        return value;
    }

    int size(int lo, int hi, const std::string& name) override {
        if (lo > hi) {
            throw SpecError(name + ": empty size range");
        }
        trace(name, lo, hi);
        long long value = 0;
        if (profile() == "tiny") {
            value = boundedRandom(lo, cappedUpper(lo, hi, 3), name);
        } else if (profile() == "small") {
            value = boundedRandom(lo, cappedUpper(lo, hi, 20), name);
        } else if (profile() == "random") {
            value = boundedRandom(lo, hi, name);
            if (ordered(hi) - ordered(lo) > 20) {
                // Keep large random sizes moderate without making small n
                // collapse onto the upper boundary.
                value = std::min(value, boundedRandom(lo, hi, name));
            }
        } else if (profile() == "degenerate") {
            value = jngen::rnd.next(2) == 0 ? lo : cappedUpper(lo, hi, 1);
        } else if (profile() == "max_size" || profile() == "max_degenerate") {
            value = hi;
        } else {
            value = boundary(lo, hi);
        }
        if (value < lo || value > hi) {
            throw SpecError(name + ": generated size escaped its range");
        }
        write_integer(value);
        return static_cast<int>(value);
    }

    std::vector<long long> array(int n, long long lo, long long hi,
                                 const std::string& name) override {
        if (n < 0) {
            throw SpecError(name + ": negative array length requested by spec");
        }
        if (lo > hi) {
            throw SpecError(name + ": empty integer range");
        }
        // ValidatorIO traces every element through integer(); one summary
        // line keeps the generation trace comparable without n lines.
        trace(name + "[]", lo, hi);
        std::vector<long long> values;
        values.reserve(static_cast<std::size_t>(n));
        if ((profile() == "degenerate" || profile() == "max_degenerate") && n > 0) {
            long long value = pickInteger(lo, hi, name);
            if (value < lo || value > hi) {
                throw SpecError(name + ": generated array value escaped its range");
            }
            for (int i = 0; i < n; ++i) {
                values.push_back(value);
                write_integer(value);
            }
            return values;
        }
        for (int i = 0; i < n; ++i) {
            long long value = pickInteger(lo, hi, name + "[" + std::to_string(i + 1) + "]");
            if (value < lo || value > hi) {
                throw SpecError(name + ": generated array value escaped its range");
            }
            values.push_back(value);
            write_integer(value);
        }
        return values;
    }

    std::string token(int minLength, int maxLength, const std::string& alphabet,
                      const std::string& name) override {
        if (minLength < 1 || minLength > maxLength || maxLength > 1000000 || alphabet.empty()) {
            throw SpecError(name + ": invalid token bounds or empty alphabet");
        }
        trace(name, minLength, maxLength);
        for (unsigned char c : alphabet) {
            if (c <= 32 || c >= 127) {
                throw SpecError(name + ": alphabet must contain visible ASCII bytes only");
            }
        }
        int length = 0;
        if (profile() == "tiny") {
            length = minLength + static_cast<int>(jngen::rnd.next(
                std::min(maxLength - minLength, 2) + 1));
        } else if (profile() == "small") {
            length = minLength + static_cast<int>(jngen::rnd.next(
                std::min(maxLength - minLength, 20) + 1));
        } else if (profile() == "degenerate") {
            length = minLength;
        } else if (profile() == "boundary_min") {
            length = minLength + (jngen::rnd.next(5) == 0 && minLength < maxLength ? 1 : 0);
        } else if (profile() == "random") {
            length = jngen::rnd.next(minLength, maxLength);
        } else if (profile() == "max_size" || profile() == "max_degenerate") {
            length = maxLength;
        } else {
            length = maxLength - (jngen::rnd.next(5) == 0 && minLength < maxLength ? 1 : 0);
        }
        char repeated = alphabet[static_cast<std::size_t>(jngen::rnd.next(
            static_cast<int>(alphabet.size())))];
        std::string value;
        value.reserve(static_cast<std::size_t>(length));
        for (int i = 0; i < length; ++i) {
            char c = repeated;
            if (profile() != "degenerate" && profile() != "max_degenerate") {
                c = alphabet[static_cast<std::size_t>(jngen::rnd.next(
                    static_cast<int>(alphabet.size())))];
            }
            value.push_back(c);
        }
        if (profile() == "max_degenerate" && alphabet.size() > 1 && length >= 2) {
            // A maximal common prefix is the worst case for prefix and hash
            // code; a counter in the last few positions keeps tokens distinct
            // when the spec promises distinctness, instead of rejection
            // sampling 64 identical strings. The counter starts at a seeded
            // offset so the profile varies across seeds even when every
            // token is one character long.
            unsigned long long counter = tokens_emitted_++ + token_offset_;
            int pos = length - 1;
            while (pos >= 0 && (counter > 0 || pos == length - 1)) {
                value[static_cast<std::size_t>(pos)] =
                    alphabet[static_cast<std::size_t>(counter % alphabet.size())];
                counter /= alphabet.size();
                --pos;
            }
        }
        write_token(value);
        return value;
    }

    std::vector<Edge> tree(int n, const std::string& name) override {
        if (n < 1) {
            throw SpecError(name + ": tree size must be positive");
        }
        jngen::Tree generated;
        if (n > 1) {
            if (profile() == "degenerate" || profile() == "max_degenerate") {
                generated = jngen::rnd.next(2) == 0 ? jngen::Tree::bamboo(n)
                                                    : jngen::Tree::star(n);
            } else if (profile() == "boundary_min") {
                generated = jngen::Tree::bamboo(n);
            } else {
                generated = jngen::Tree::random(n);
            }
        }
        generated = generated.shuffled();
        std::vector<Edge> edges;
        for (const auto& edge : generated.edges()) {
            Edge out{edge.first + 1, edge.second + 1};
            edges.push_back(out);
            write_integer(out.u);
            write_integer(out.v);
            eoln();
        }
        return edges;
    }

    void eoln() override {
        out_.put('\n');
        line_start_ = true;
        checkOutput();
    }

    void eof() override { mark_eof(); }

    void write_integer(long long value) override {
        separator();
        out_ << value;
        checkOutput();
    }

    void write_token(const std::string& value) override {
        if (value.empty()) {
            throw SpecError("write_token cannot emit an empty token");
        }
        for (unsigned char c : value) {
            if (c <= 32 || c >= 127) {
                throw SpecError("write_token accepts visible non-space ASCII only");
            }
        }
        separator();
        out_ << value;
        checkOutput();
    }

    long long random(long long lo, long long hi) override {
        return boundedRandom(lo, hi, "random");
    }

private:
    long long boundary(long long lo, long long hi) {
        if (lo == hi) {
            return lo;
        }
        ++operations_;
        // One operation in five is nudged off the edge, chosen by the seeded
        // generator: a modular counter made every seed produce the same
        // first input that survived a distinctness ensure (task 2: 1200
        // points all at (-10000,-10000) except one), so the fuzzer saw one
        // boundary input instead of many.
        bool nudge = jngen::rnd.next(5) == 0;
        if (profile() == "boundary_min") {
            return nudge ? lo + 1 : lo;
        }
        // boundary_max and max_size put sizes and values at the upper edge;
        // one operation is nudged so different seeds retain useful variety.
        return nudge ? hi - 1 : hi;
    }

    long long pickInteger(long long lo, long long hi, const std::string& name) {
        if (lo > hi) {
            throw SpecError(name + ": empty integer range");
        }
        if (profile() == "tiny") {
            return boundedRandom(lo, cappedUpper(lo, hi, 3), name);
        }
        if (profile() == "small") {
            return boundedRandom(lo, cappedUpper(lo, hi, 100), name);
        }
        if (profile() == "random" || profile() == "max_size") {
            // max_size puts every size at its upper bound but draws the
            // values at random: all-maximal values repeat the same bytes
            // on every seed, while maximal size with random content is the
            // shape that finds timeouts, hash collisions and overflow.
            return boundedRandom(lo, hi, name);
        }
        if (profile() == "degenerate" || profile() == "max_degenerate") {
            switch (jngen::rnd.next(3)) {
            case 0:
                return lo;
            case 1:
                return hi;
            default:
                return midpoint(lo, hi);
            }
        }
        return boundary(lo, hi);
    }

    void separator() {
        if (!line_start_) {
            out_.put(' ');
        }
        line_start_ = false;
    }

    void checkOutput() {
        if (out_.tellp() > maxGeneratedBytes) {
            throw SpecError("generated output exceeds the 16 MiB harness cap: a size drawn at its upper bound ignores a total ('sum of n over all test cases') or the statement's input size limit; bound every size by what the remaining input may still use before drawing it");
        }
    }

    std::ostream& out_;
    bool line_start_ = true;
    unsigned long long operations_ = 0;
    unsigned long long tokens_emitted_ = 0;
    unsigned long long token_offset_ = 0;
};

bool knownProfile(const std::string& profile) {
    static const std::vector<std::string> profiles = {
        "boundary_min", "boundary_max", "degenerate", "tiny", "small", "random", "max_size", "max_degenerate"};
    return std::find(profiles.begin(), profiles.end(), profile) != profiles.end();
}

} // namespace

int runGenerator(SpecFunction function, IO::Seed seed, const std::string& profile, std::string* trace) {
    if (!knownProfile(profile)) {
        std::cerr << "unknown profile: " << profile << '\n';
        return 2;
    }
    std::string lastFailure;
    for (int attempt = 0; attempt < maxGenerationAttempts; ++attempt) {
        std::ostringstream output;
        IO::Seed attemptSeed = seed + static_cast<IO::Seed>(attempt) * 0x9e3779b97f4a7c15ULL;
        GeneratorIO io(output, attemptSeed, profile);
        if (trace != nullptr) {
            trace->clear();
        }
        io.trace_to(trace);
        try {
            function(io);
            io.finish();
            std::cout << output.str();
            return 0;
        } catch (const InputFailure& failure) {
            // Constraint-directed rejection sampling is deliberately bounded:
            // an impossible spec is a synthesis error, not an infinite loop.
            lastFailure = failure.what();
        } catch (const std::exception& error) {
            std::cerr << "spec generation error: " << error.what() << '\n';
            return 2;
        } catch (...) {
            std::cerr << "spec generation error: unknown exception\n";
            return 2;
        }
    }
    std::cerr << "generation ensure failed after " << maxGenerationAttempts
              << " attempts: " << lastFailure << '\n';
    return 2;
}
