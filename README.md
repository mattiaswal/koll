# koll

Web application for configuring a network of RESTCONF devices as one
unit. Built for Infix, meant to work with any RESTCONF device.

Status: device inventory and topology map. Configuration is not
implemented yet.

## Build and run

Needs Go and Node.js.

    make
    ./koll            # serves http://127.0.0.1:8080, project in network.json
    ./koll -sim       # six simulated switches, nothing saved

Add one device by address. Its LLDP neighbors show up dashed on the map
and can be added with the same credentials from the side panel.

The project file stores device passwords in clear text, mode 0600. The
UI has no login, so keep it on localhost.

## Layout

    internal/restconf   RESTCONF client
    internal/device     reads identity, YANG modules, interfaces, LLDP
    internal/topology   builds the graph from LLDP neighbors
    internal/project    inventory and map layout, saved as JSON
    internal/sim        fake devices for tests and -sim
    internal/server     HTTP API for the UI
    web                 frontend (TypeScript, Cytoscape.js)
