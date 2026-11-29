#include "io.hpp"

void spec(IO& io) {
    auto value = io.token(1, 8, "abc", "word");
    io.eoln();
    io.ensure(!value.empty(), "word is not empty");
    io.eof();
}
