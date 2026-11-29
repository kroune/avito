#include "io.hpp"
#include <limits>

void spec(IO& io) {
    long long value = 0;
    if (io.profile() == "tiny") {
        value = io.integer(std::numeric_limits<long long>::min(), 0, "nonpositive");
    } else if (io.profile() == "small") {
        value = io.integer(0, std::numeric_limits<long long>::max(), "nonnegative");
    } else {
        value = io.integer(std::numeric_limits<long long>::min(),
                           std::numeric_limits<long long>::max(), "full_int64");
    }
    io.eoln();
    io.eof();
}
