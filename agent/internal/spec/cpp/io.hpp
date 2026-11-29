#ifndef HACKAGENT_SPEC_IO_HPP
#define HACKAGENT_SPEC_IO_HPP

#include <cstddef>
#include <stdexcept>
#include <string>
#include <utility>
#include <vector>

// InputFailure is a verdict in validation mode and a retry request in
// generation mode. SpecError is always a harness/spec error (exit 2).
class InputFailure : public std::runtime_error {
public:
    explicit InputFailure(const std::string& reason) : std::runtime_error(reason) {}
};

class SpecError : public std::runtime_error {
public:
    explicit SpecError(const std::string& reason) : std::runtime_error(reason) {}
};

struct Edge {
    int u;
    int v;
};

// IO is the complete task-facing interface. A task implements exactly one
// void spec(IO&). The harness supplies ValidatorIO and GeneratorIO in separate
// translation units, so the same calls respectively parse and emit one format.
class IO {
public:
    using Seed = unsigned long long;

    IO(bool generation, Seed seed, std::string profile)
        : generation_(generation), seed_(seed), profile_(std::move(profile)) {}
    virtual ~IO() = default;

    bool is_gen() const { return generation_; }
    Seed seed() const { return seed_; }
    const std::string& profile() const { return profile_; }

    virtual long long integer(long long lo, long long hi,
                              const std::string& name = "integer") = 0;
    virtual int size(int lo, int hi, const std::string& name = "size") = 0;
    virtual std::vector<long long> array(int n, long long lo, long long hi,
                                         const std::string& name = "value") = 0;
    virtual std::string token(int min_length, int max_length,
                              const std::string& alphabet = "abcdefghijklmnopqrstuvwxyz",
                              const std::string& name = "token") = 0;
    // A tree is n-1 undirected 1-based edges, one per line. ValidatorIO checks
    // endpoints, self-loops, cycles and connectivity with DSU.
    virtual std::vector<Edge> tree(int n, const std::string& name = "tree") = 0;

    virtual void eoln() = 0;
    virtual void eof() = 0;

    void ensure(bool condition, const std::string& reason) const {
        if (!condition) {
            throw InputFailure(reason);
        }
    }

    // Exceptional constructive generation. These methods and random() are
    // valid only inside if (io.is_gen()); ValidatorIO turns them into exit 2.
    virtual void write_integer(long long) {
        throw SpecError("write_integer is available only in generation mode");
    }
    virtual void write_token(const std::string&) {
        throw SpecError("write_token is available only in generation mode");
    }
    virtual long long random(long long, long long) {
        throw SpecError("random is available only in generation mode");
    }

    void finish() const {
        if (!eof_called_) {
            throw SpecError("spec must call io.eof() exactly once before returning");
        }
    }

    // Range trace: one line per ranged call, "<name> <lo> <hi>", so the
    // harness can compare what the generation branch and the validation
    // branch of a spec declare for the same input. Enabled by the harness,
    // never by a spec.
    void trace_to(std::string* sink) { trace_ = sink; }

protected:
    void trace(const std::string& name, long long lo, long long hi) const {
        if (trace_ != nullptr) {
            trace_->append(name).append(" ").append(std::to_string(lo)).append(" ")
                .append(std::to_string(hi)).append("\n");
        }
    }

    void mark_eof() {
        if (eof_called_) {
            throw SpecError("io.eof() called more than once");
        }
        eof_called_ = true;
    }

private:
    bool generation_;
    Seed seed_;
    std::string profile_;
    bool eof_called_ = false;
    std::string* trace_ = nullptr;
};

using SpecFunction = void (*)(IO&);

#endif
