#include "io.hpp"

void spec(IO& io) {
    int n = io.size(1, 3, "n");
    io.eoln();
    io.ensure(n >= 1 && n <= 3, "small random size stays in range");
    io.eof();
}
