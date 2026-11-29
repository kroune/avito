#include "io.hpp"

#include <iostream>
#include <limits>
#include <string>

void spec(IO& io);
int runValidator(SpecFunction function, const std::string& path);
int runGenerator(SpecFunction function, IO::Seed seed, const std::string& profile);

namespace {

void usage() {
    std::cerr << "usage: spec validate <file> | spec gen <seed> <profile> | spec profiles\n";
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
    if (argc == 3 && std::string(argv[1]) == "validate") {
        return runValidator(spec, argv[2]);
    }
    if (argc == 4 && std::string(argv[1]) == "gen") {
        IO::Seed seed = 0;
        if (!parseSeed(argv[2], seed)) {
            usage();
            return 2;
        }
        return runGenerator(spec, seed, argv[3]);
    }
    usage();
    return 2;
}
