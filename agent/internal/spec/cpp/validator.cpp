#define TESTLIB_THROW_EXIT_EXCEPTION_INSTEAD_OF_EXIT
#include "vendor/testlib.h"
#undef ensure

#include "io.hpp"

#include <algorithm>
#include <cerrno>
#include <cstdio>
#include <fstream>
#include <iostream>
#include <iterator>
#include <string>
#include <vector>

namespace {

constexpr std::size_t maxInputBytes = 64u * 1024u * 1024u;
constexpr std::size_t maxBlankRun = 102400;

// The harness owns CLI setup and explicitly requires io.eof(). Disable
// testlib's process-global final guard, which otherwise insists on its own
// registerValidation() entry point even for `spec profiles`.
struct HarnessGuard {
    HarnessGuard() {
        TestlibFinalizeGuard::registered = true;
        TestlibFinalizeGuard::alive = false;
    }
} harnessGuard;

class ValidatorIO final : public IO {
public:
    explicit ValidatorIO(InStream& input) : IO(false, 0, ""), input_(input) {}

    long long integer(long long lo, long long hi, const std::string& name) override {
        trace(name, lo, hi);
        return readInteger(lo, hi, name);
    }

    long long readInteger(long long lo, long long hi, const std::string& name) {
        if (lo > hi) {
            throw SpecError(name + ": empty integer range");
        }
        // Strict testlib deliberately does not skip blanks itself. The IO
        // abstraction owns separators, so specs never need readSpace calls.
        std::string raw = readTokenAt(name);
        // '+' is numeric grammar, not a blanket byte-rule for string tokens.
        // token() may quite legitimately declare an alphabet containing '+'.
        ensure(!raw.empty() && raw[0] != '+',
               name + ": plus sign is not allowed on an integer");
        bool negative = raw.size() > 1 && raw[0] == '-';
        std::size_t begin = negative || raw[0] == '-' ? 1 : 0;
        ensure(begin < raw.size(), name + ": expected integer, found " + raw);
        for (std::size_t i = begin; i < raw.size(); ++i) {
            ensure(raw[i] >= '0' && raw[i] <= '9',
                   name + ": expected integer, found " + raw);
        }
        // Match the judge: leading zeroes are accepted, but raw digit count
        // may not exceed the largest endpoint's digit count.
        std::string loText = std::to_string(lo);
        std::string hiText = std::to_string(hi);
        std::size_t loDigits = loText.size() - (!loText.empty() && loText[0] == '-' ? 1 : 0);
        std::size_t hiDigits = hiText.size() - (!hiText.empty() && hiText[0] == '-' ? 1 : 0);
        std::size_t maxDigits = std::max(loDigits, hiDigits);
        ensure(raw.size() - begin <= maxDigits,
               name + ": too many digits for the declared range");
        std::size_t nonzero = raw.find_first_not_of('0', begin);
        std::string canonical = nonzero == std::string::npos ? "0" : raw.substr(nonzero);
        if (negative && canonical != "0") {
            canonical.insert(canonical.begin(), '-');
        }
        // testlib performs the final int64 conversion and overflow checks on
        // a canonical token (its raw reader intentionally rejects zero-padded
        // integers, which this judge accepts).
        long long value = stringToLongLong(input_, canonical);
        ensure(value >= lo && value <= hi,
               name + "=" + std::to_string(value) + " violates the range [" +
                   std::to_string(lo) + ", " + std::to_string(hi) + "]");
        return value;
    }

    int size(int lo, int hi, const std::string& name) override {
        return static_cast<int>(integer(lo, hi, name));
    }

    std::vector<long long> array(int n, long long lo, long long hi,
                                 const std::string& name) override {
        if (n < 0) {
            throw SpecError(name + ": negative array length requested by spec");
        }
        std::vector<long long> values;
        values.reserve(static_cast<std::size_t>(n));
        trace(name + "[]", lo, hi);
        for (int i = 0; i < n; ++i) {
            values.push_back(readInteger(lo, hi, name + "[" + std::to_string(i + 1) + "]"));
        }
        return values;
    }

    std::string token(int minLength, int maxLength, const std::string& alphabet,
                      const std::string& name) override {
        checkTokenArguments(minLength, maxLength, alphabet);
        trace(name, minLength, maxLength);
        std::string value = readTokenAt(name);
        ensure(static_cast<int>(value.size()) >= minLength &&
                   static_cast<int>(value.size()) <= maxLength,
               name + ": length " + std::to_string(value.size()) + " outside [" +
                   std::to_string(minLength) + ", " + std::to_string(maxLength) + "]");
        ensure(value.find_first_not_of(alphabet) == std::string::npos,
               name + ": byte outside the declared alphabet");
        return value;
    }

    std::vector<Edge> tree(int n, const std::string& name) override {
        if (n < 1) {
            throw SpecError(name + ": tree size must be positive");
        }
        std::vector<int> parent(static_cast<std::size_t>(n));
        for (int i = 0; i < n; ++i) {
            parent[static_cast<std::size_t>(i)] = i;
        }
        auto root = [&](int v) {
            while (parent[static_cast<std::size_t>(v)] != v) {
                int p = parent[static_cast<std::size_t>(v)];
                parent[static_cast<std::size_t>(v)] = parent[static_cast<std::size_t>(p)];
                v = parent[static_cast<std::size_t>(v)];
            }
            return v;
        };
        std::vector<Edge> edges;
        edges.reserve(static_cast<std::size_t>(n - 1));
        for (int i = 0; i + 1 < n; ++i) {
            int u = size(1, n, name + " endpoint");
            int v = size(1, n, name + " endpoint");
            eoln();
            ensure(u != v, name + ": self-loop at edge " + std::to_string(i + 1));
            int ru = root(u - 1);
            int rv = root(v - 1);
            ensure(ru != rv, name + ": cycle or disconnected graph at edge " +
                                 std::to_string(i + 1));
            parent[static_cast<std::size_t>(ru)] = rv;
            edges.push_back({u, v});
        }
        return edges;
    }

    void eoln() override {
        skipHorizontalBlanks();
        // The judge accepts a missing final newline. If more tokens are
        // required, their subsequent read still fails at EOF.
        if (input_.eof()) {
            return;
        }
        // testlib's eoln() consumes the newline when it finds one; its own
        // message ("Expected EOLN") has no position, and the writer needs
        // to see which line still had tokens.
        if (!input_.eoln()) {
            throw InputFailure("line " + std::to_string(line_) + ": expected end of line after \"" + last_ +
                               "\" but found \"" + peekToken() + "\"; the spec's io.eoln() sits where the input has more tokens on the same line (compare the samples, not just the statement prose)");
        }
        ++line_;
    }

    void eof() override {
        skipHorizontalBlanks();
        if (!input_.eof() && !input_.seekEof()) {
            throw InputFailure("line " + std::to_string(line_) + ": expected end of input after \"" + last_ +
                               "\" but found \"" + peekToken() + "\"; the input has more content than the spec reads");
        }
        input_.readEof();
        mark_eof();
    }

private:
    static void checkTokenArguments(int minLength, int maxLength,
                                    const std::string& alphabet) {
        if (minLength < 1 || minLength > maxLength || maxLength > 1000000 || alphabet.empty()) {
            throw SpecError("invalid token bounds or empty alphabet");
        }
        for (unsigned char c : alphabet) {
            if (c <= 32 || c >= 127) {
                throw SpecError("token alphabet must contain visible ASCII bytes only");
            }
        }
    }

    // testlib's skipBlanks also consumes newlines, which would erase the
    // format's line boundaries. Skip only spaces and tabs instead.
    void skipHorizontalBlanks() {
        while (!input_.eof()) {
            char c = input_.readChar();
            if (c == ' ' || c == '\t') {
                continue;
            }
            input_.unreadChar(c);
            break;
        }
    }

    // peekToken shows what the stream holds next, for messages only: the
    // characters are read and pushed back.
    std::string peekToken() {
        std::string out;
        if (input_.eof()) {
            return "<end of input>";
        }
        while (!input_.eof() && out.size() < 24) {
            char c = input_.readChar();
            if (c == ' ' || c == '\t' || c == '\n' || c == '\r') {
                input_.unreadChar(c);
                break;
            }
            out.push_back(c);
        }
        for (std::size_t i = out.size(); i > 0; --i) {
            input_.unreadChar(out[i - 1]);
        }
        return out;
    }

    // readTokenAt reads one token and records it for positional messages.
    std::string readTokenAt(const std::string& name) {
        skipHorizontalBlanks();
        if (input_.eof()) {
            throw InputFailure("line " + std::to_string(line_) + ": expected " + name + " but the input ended after \"" + last_ + "\"");
        }
        {
            char c = input_.readChar();
            input_.unreadChar(c);
            if (c == '\n' || c == '\r') {
                throw InputFailure("line " + std::to_string(line_) + ": expected " + name + " but the line ended after \"" + last_ +
                                   "\"; the spec reads more tokens on this line than the input has (compare the samples, not just the statement prose)");
            }
        }
        std::string raw = input_.readToken();
        last_ = raw.size() > 24 ? raw.substr(0, 24) + "…" : raw;
        return raw;
    }

    InStream& input_;
    int line_ = 1;
    std::string last_ = "<start>";
};

std::string normalizedInput(const std::string& path) {
    std::ifstream in(path, std::ios::binary);
    if (!in) {
        throw SpecError("cannot open input file: " + path);
    }
    in.seekg(0, std::ios::end);
    std::streamoff length = in.tellg();
    if (length < 0) {
        throw SpecError("cannot determine input size: " + path);
    }
    if (static_cast<unsigned long long>(length) > maxInputBytes) {
        throw SpecError("input exceeds the 64 MiB harness cap");
    }
    in.seekg(0, std::ios::beg);
    std::string raw((std::istreambuf_iterator<char>(in)), std::istreambuf_iterator<char>());
    if (in.bad()) {
        throw SpecError("cannot read input file: " + path);
    }
    if (raw.size() > maxInputBytes) {
        throw SpecError("input exceeds the 64 MiB harness cap");
    }
    if (raw.empty()) {
        throw InputFailure("empty input");
    }
    if (raw.size() >= 3 && static_cast<unsigned char>(raw[0]) == 0xef &&
        static_cast<unsigned char>(raw[1]) == 0xbb &&
        static_cast<unsigned char>(raw[2]) == 0xbf) {
        throw InputFailure("UTF-8 BOM at the start of the file");
    }
    for (std::size_t i = 0; i < raw.size(); ++i) {
        unsigned char c = static_cast<unsigned char>(raw[i]);
        if (c == 0) {
            throw InputFailure("NUL byte at offset " + std::to_string(i));
        }
        if (c >= 0x80) {
            throw InputFailure("non-ASCII byte at offset " + std::to_string(i));
        }
    }

    std::string text;
    text.reserve(raw.size());
    for (std::size_t i = 0; i < raw.size(); ++i) {
        if (raw[i] == '\r') {
            if (i + 1 < raw.size() && raw[i + 1] == '\n') {
                continue;
            }
            throw InputFailure("lone carriage return at offset " + std::to_string(i));
        }
        text.push_back(raw[i]);
    }

    std::vector<std::string> lines;
    std::size_t start = 0;
    while (true) {
        std::size_t end = text.find('\n', start);
        if (end == std::string::npos) {
            lines.push_back(text.substr(start));
            break;
        }
        lines.push_back(text.substr(start, end - start));
        start = end + 1;
    }
    auto whitespaceOnly = [](const std::string& line) {
        return line.find_first_not_of(" \t") == std::string::npos;
    };
    while (!lines.empty() && whitespaceOnly(lines.back())) {
        lines.pop_back();
    }
    if (lines.empty()) {
        throw InputFailure("input holds no tokens");
    }
    for (std::size_t i = 0; i < lines.size(); ++i) {
        if (whitespaceOnly(lines[i])) {
            throw InputFailure("blank line " + std::to_string(i + 1) +
                               " before the end of the content");
        }
        std::size_t run = 0;
        for (char c : lines[i]) {
            run = (c == ' ' || c == '\t') ? run + 1 : 0;
            if (run > maxBlankRun) {
                throw InputFailure("line " + std::to_string(i + 1) +
                                   " holds a run of more than 102400 blanks");
            }
        }
    }

    std::string out;
    for (std::size_t i = 0; i < lines.size(); ++i) {
        out += lines[i];
        if (i + 1 < lines.size() || (!text.empty() && text.back() == '\n')) {
            out.push_back('\n');
        }
    }
    return out;
}

} // namespace

int runValidator(SpecFunction function, const std::string& path, std::string* trace) {
    try {
        std::string bytes = normalizedInput(path);
        std::FILE* file = std::tmpfile();
        if (file == nullptr) {
            throw SpecError("tmpfile failed");
        }
        if (!bytes.empty() && std::fwrite(bytes.data(), 1, bytes.size(), file) != bytes.size()) {
            std::fclose(file);
            throw SpecError("cannot buffer input for testlib");
        }
        std::rewind(file);
        InStream input;
        input.init(file, _input);
        input.strict = true;
        ValidatorIO io(input);
        io.trace_to(trace);
        function(io);
        io.finish();
        // InStream owns and closes the FILE* passed to init().
        std::cout << "ok\n";
        return 0;
    } catch (const exit_exception&) {
        // Every testlib read failure is an input verdict. The macro above
        // keeps testlib from terminating before this contract can map it.
        return 1;
    } catch (const InputFailure& failure) {
        std::cerr << failure.what() << '\n';
        return 1;
    } catch (const std::exception& error) {
        std::cerr << "spec error: " << error.what() << '\n';
        return 2;
    } catch (...) {
        std::cerr << "spec error: unknown exception\n";
        return 2;
    }
}
