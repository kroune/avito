#include "io.hpp"

#include <iostream>
#include <limits>
#include <string>

void spec(IO& io);
int runValidator(SpecFunction function, const std::string& path, std::string* trace);
int runGenerator(SpecFunction function, IO::Seed seed, const std::string& profile, std::string* trace);

namespace {

void usage() {
    std::cerr << "usage: spec validate <file> | spec gen <seed> <profile> | spec profiles\n"
                 "       spec trace-validate <file> | spec trace-gen <seed> <profile>\n";
}

bool parseSeed(const std::string& text, IO::Seed& seed) {
    if (text.empty()) {
        return false;
    }
    seed = 0;
    for (unsigned char c : text) {
        if (c < '0' || c > '9') {
            return false;
        }
        unsigned digit = c - '0';
        if (seed > (std::numeric_limits<IO::Seed>::max() - digit) / 10) {
            return false;
        }
        seed = seed * 10 + digit;
    }
    return true;
}

} // namespace

int main(int argc, char** argv) {
    if (argc == 2 && std::string(argv[1]) == "profiles") {
        std::cout << "boundary_min\nboundary_max\ndegenerate\ntiny\nsmall\nrandom\nmax_size\nmax_degenerate\n";
        return 0;
    }
    // The trace-* commands behave like validate/gen but print every ranged
    // call ("name lo hi" per line) to stderr after the run, so the harness
    // can compare what the two branches of one spec declare.
    std::string command = argc >= 2 ? argv[1] : "";
    bool traced = command.rfind("trace-", 0) == 0;
    if (traced) {
        command = command.substr(6);
    }
    std::string trace;
    std::string* sink = traced ? &trace : nullptr;
    int code = 2;
    if (argc == 3 && command == "validate") {
        code = runValidator(spec, argv[2], sink);
    } else if (argc == 4 && command == "gen") {
        IO::Seed seed = 0;
        if (!parseSeed(argv[2], seed)) {
            usage();
            return 2;
        }
        code = runGenerator(spec, seed, argv[3], sink);
    } else {
        usage();
        return 2;
    }
    if (traced) {
        std::cerr << "--trace--\n" << trace;
    }
    return code;
}
